package webauthn

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
	"github.com/go-webauthn/webauthn/protocol"
	wa "github.com/go-webauthn/webauthn/webauthn"
)

// Config configures the passkey flow.
type Config struct {
	// RPID is the relying-party ID: the registrable domain the passkeys belong to
	// ("example.com"). Passkeys cannot be used on other domains.
	RPID string
	// RPName is the display name shown by the browser.
	RPName string
	// Origins are the exact origins that may perform ceremonies
	// ("https://app.example.com").
	Origins []string
	// StateKey signs the cookie that carries a ceremony's challenge between its
	// two requests (at least 32 random bytes; the same on every replica).
	StateKey []byte
	// Store keeps accounts and credentials. Required.
	Store Store
	// Establisher signs the user in after a passkey login. Required.
	Establisher security.Establisher
	// Mapper turns the passkey's subject into the application identity, usually
	// to attach current roles. Default: the subject unchanged, no roles.
	Mapper security.IdentityMapper
	// Path is the route prefix (default "/webauthn").
	Path string
	// RequireUserVerification demands a PIN or biometric on every ceremony; the
	// default is "preferred".
	RequireUserVerification bool
	// Insecure drops the Secure flag of the ceremony cookie (local development
	// over http://localhost only).
	Insecure bool
	Logger   *slog.Logger
}

// Passkeys is the WebAuthn flow. It implements security.Flow and mounts:
//
//	POST {Path}/register/begin    signed-in user: creation options
//	POST {Path}/register/finish   signed-in user: store the new passkey
//	POST {Path}/login/begin       anyone: assertion options (no username needed)
//	POST {Path}/login/finish      anyone: verify the passkey and sign in
type Passkeys struct {
	cfg    Config
	wa     *wa.WebAuthn
	router *web.Router
	now    func() time.Time

	spentMu sync.Mutex
	spent   map[string]int64 // challenge -> expiry: ceremonies already finished here
}

// maxSpent bounds the record of finished ceremonies.
const maxSpent = 100_000

// spend records a ceremony's challenge as used and reports whether it was
// unused. Clearing the cookie is the browser's business; this is what makes a
// ceremony single-use on this instance even if its cookie and response are
// replayed within the five minutes it is valid. Several instances each keep
// their own record.
func (p *Passkeys) spend(challenge string, expires int64) bool {
	p.spentMu.Lock()
	defer p.spentMu.Unlock()
	now := p.now().Unix()
	if p.spent == nil {
		p.spent = map[string]int64{}
	}
	if _, used := p.spent[challenge]; used {
		return false
	}
	if len(p.spent) >= maxSpent {
		for c, exp := range p.spent {
			if exp < now {
				delete(p.spent, c)
			}
		}
		if len(p.spent) >= maxSpent {
			return false // full of live ceremonies: refuse rather than forget one
		}
	}
	p.spent[challenge] = expires
	return true
}

const cookieName = "graft_webauthn"

// New validates cfg and returns the flow. Register it with security.WithFlows.
func New(cfg Config) (*Passkeys, error) {
	if cfg.Store == nil || cfg.Establisher == nil {
		return nil, errors.New("webauthn: a Store and an Establisher are required")
	}
	if cfg.RPID == "" || len(cfg.Origins) == 0 {
		return nil, errors.New("webauthn: RPID and Origins are required")
	}
	if len(cfg.StateKey) < 32 {
		return nil, errors.New("webauthn: StateKey must be at least 32 bytes")
	}
	if cfg.RPName == "" {
		cfg.RPName = cfg.RPID
	}
	if cfg.Path == "" {
		cfg.Path = "/webauthn"
	}
	cfg.Path = "/" + strings.Trim(cfg.Path, "/")
	if cfg.Mapper == nil {
		cfg.Mapper = func(_ context.Context, p security.Principal) (graft.Identity, error) {
			return graft.Identity{Subject: p.Subject, Claims: map[string]any{"auth_method": "passkey"}}, nil
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	uv := protocol.VerificationPreferred
	if cfg.RequireUserVerification {
		uv = protocol.VerificationRequired
	}
	w, err := wa.New(&wa.Config{RPID: cfg.RPID, RPDisplayName: cfg.RPName, RPOrigins: cfg.Origins,
		AuthenticatorSelection: protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(), UserVerification: uv}})
	if err != nil {
		return nil, fmt.Errorf("webauthn: %w", err)
	}
	return &Passkeys{cfg: cfg, wa: w, now: time.Now}, nil
}

// Name implements security.Flow.
func (p *Passkeys) Name() string { return "webauthn" }

// Mount implements security.Flow.
func (p *Passkeys) Mount(r *web.Router) error {
	p.router = r
	r.HandleFunc("POST "+p.cfg.Path+"/register/begin", p.registerBegin)
	r.HandleFunc("POST "+p.cfg.Path+"/register/finish", p.registerFinish)
	r.HandleFunc("POST "+p.cfg.Path+"/login/begin", p.loginBegin)
	r.HandleFunc("POST "+p.cfg.Path+"/login/finish", p.loginFinish)
	return nil
}

// user adapts an Account and its credentials to the library's User.
type user struct {
	a     Account
	creds []wa.Credential
}

func (u user) WebAuthnID() []byte                   { return u.a.Handle }
func (u user) WebAuthnName() string                 { return u.a.Name }
func (u user) WebAuthnDisplayName() string          { return u.a.DisplayName }
func (u user) WebAuthnCredentials() []wa.Credential { return u.creds }

type ceremony struct {
	Purpose string         `json:"p"`
	Session wa.SessionData `json:"s"`
	Expires int64          `json:"e"` // the library leaves SessionData.Expires zero unless timeouts are configured
}

func (p *Passkeys) sign(payload []byte) string {
	m := hmac.New(sha256.New, p.cfg.StateKey)
	m.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (p *Passkeys) unsign(v string) ([]byte, bool) {
	a, b, ok := strings.Cut(v, ".")
	if !ok {
		return nil, false
	}
	payload, e1 := base64.RawURLEncoding.DecodeString(a)
	mac, e2 := base64.RawURLEncoding.DecodeString(b)
	if e1 != nil || e2 != nil {
		return nil, false
	}
	m := hmac.New(sha256.New, p.cfg.StateKey)
	m.Write(payload)
	return payload, hmac.Equal(mac, m.Sum(nil))
}

func (p *Passkeys) setCeremony(w http.ResponseWriter, purpose string, s *wa.SessionData) {
	raw, _ := json.Marshal(ceremony{purpose, *s, p.now().Add(5 * time.Minute).Unix()})
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: p.sign(raw), Path: p.cfg.Path, MaxAge: 300,
		HttpOnly: true, Secure: !p.cfg.Insecure, SameSite: http.SameSiteStrictMode})
}

// takeCeremony reads and clears the ceremony cookie; a ceremony is single-use.
func (p *Passkeys) takeCeremony(w http.ResponseWriter, r *http.Request, purpose string) (wa.SessionData, bool) {
	c, err := r.Cookie(cookieName)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: p.cfg.Path, MaxAge: -1, HttpOnly: true, Secure: !p.cfg.Insecure})
	if err != nil {
		return wa.SessionData{}, false
	}
	raw, ok := p.unsign(c.Value)
	var cer ceremony
	if !ok || json.Unmarshal(raw, &cer) != nil || cer.Purpose != purpose || p.now().Unix() > cer.Expires ||
		!p.spend(cer.Session.Challenge, cer.Expires) {
		return wa.SessionData{}, false
	}
	return cer.Session, true
}

// writeJSON answers with v as the data of a success envelope.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, msg string, v any) {
	w.Header().Set("Cache-Control", "no-store")
	web.WriteEnvelope(w, r, status, web.Envelope[any]{Msg: msg, Data: v})
}

var errCeremony = errs.BadRequest("PASSKEY_CEREMONY_INVALID", "the passkey request expired or does not match; start again")

// caller authenticates the request with the application's guard.
func (p *Passkeys) caller(r *http.Request) (*http.Request, graft.Identity, error) {
	g := p.router.Guard()
	if g == nil {
		return r, graft.Identity{}, errs.Unavailable("AUTH_NOT_CONFIGURED", "no security module is installed")
	}
	r, err := g.Authorize(r, web.Access{Endpoint: "webauthn.register", Auth: &web.AuthSpec{}})
	if err != nil {
		return r, graft.Identity{}, err
	}
	id, ok := graft.IdentityFrom(r.Context())
	if !ok || id.Subject == "" {
		return r, graft.Identity{}, errs.Unauthorized("UNAUTHENTICATED", "authentication is required")
	}
	return r, id, nil
}

func (p *Passkeys) accountFor(ctx context.Context, id graft.Identity) (user, error) {
	a, ok, err := p.cfg.Store.AccountBySubject(ctx, id.Subject)
	if err != nil {
		return user{}, err
	}
	if !ok {
		h := make([]byte, 64)
		if _, err := rand.Read(h); err != nil {
			return user{}, err
		}
		name, _ := id.Claims["email"].(string)
		if name == "" {
			name = id.Subject
		}
		display, _ := id.Claims["name"].(string)
		if display == "" {
			display = name
		}
		a = Account{Handle: h, Subject: id.Subject, Name: name, DisplayName: display}
		if err := p.cfg.Store.SaveAccount(ctx, a); err != nil {
			return user{}, err
		}
	}
	creds, err := p.cfg.Store.Credentials(ctx, a.Handle)
	return user{a, creds}, err
}

func (p *Passkeys) registerBegin(w http.ResponseWriter, r *http.Request) {
	r, id, err := p.caller(r)
	if err != nil {
		web.WriteError(w, r, err)
		return
	}
	u, err := p.accountFor(r.Context(), id)
	if err != nil {
		web.WriteError(w, r, errs.Internal(err))
		return
	}
	opts, sess, err := p.wa.BeginRegistration(u, wa.WithExclusions(wa.Credentials(u.creds).CredentialDescriptors()))
	if err != nil {
		web.WriteError(w, r, errs.Internal(err))
		return
	}
	p.setCeremony(w, "register:"+id.Subject, sess)
	writeJSON(w, r, http.StatusOK, "", opts)
}

func (p *Passkeys) registerFinish(w http.ResponseWriter, r *http.Request) {
	r, id, err := p.caller(r)
	if err != nil {
		web.WriteError(w, r, err)
		return
	}
	sess, ok := p.takeCeremony(w, r, "register:"+id.Subject)
	if !ok {
		web.WriteError(w, r, errCeremony)
		return
	}
	u, err := p.accountFor(r.Context(), id)
	if err != nil {
		web.WriteError(w, r, errs.Internal(err))
		return
	}
	cred, err := p.wa.FinishRegistration(u, sess, r)
	if err != nil {
		p.cfg.Logger.Info("webauthn: registration rejected", "subject", id.Subject, "error", err)
		web.WriteError(w, r, errs.BadRequest("PASSKEY_REGISTRATION_FAILED", "the passkey could not be verified"))
		return
	}
	if err := p.cfg.Store.AddCredential(r.Context(), u.a.Handle, *cred); err != nil {
		web.WriteError(w, r, errs.BadRequest("PASSKEY_REGISTRATION_FAILED", "the passkey could not be saved"))
		return
	}
	p.cfg.Logger.Info("webauthn: passkey registered", "subject", id.Subject)
	writeJSON(w, r, http.StatusCreated, "passkey registered", nil)
}

func (p *Passkeys) loginBegin(w http.ResponseWriter, r *http.Request) {
	opts, sess, err := p.wa.BeginDiscoverableLogin()
	if err != nil {
		web.WriteError(w, r, errs.Internal(err))
		return
	}
	p.setCeremony(w, "login", sess)
	writeJSON(w, r, http.StatusOK, "", opts)
}

func (p *Passkeys) loginFinish(w http.ResponseWriter, r *http.Request) {
	sess, ok := p.takeCeremony(w, r, "login")
	if !ok {
		web.WriteError(w, r, errCeremony)
		return
	}
	ctx := r.Context()
	var acct Account
	lookup := func(_, handle []byte) (wa.User, error) {
		a, found, err := p.cfg.Store.AccountByHandle(ctx, handle)
		if err != nil || !found {
			return nil, errors.New("unknown user handle")
		}
		creds, err := p.cfg.Store.Credentials(ctx, a.Handle)
		acct = a
		return user{a, creds}, err
	}
	_, cred, err := p.wa.FinishPasskeyLogin(lookup, sess, r)
	if err != nil || cred == nil || cred.Authenticator.CloneWarning {
		p.cfg.Logger.Warn("webauthn: login rejected", "error", err, "clone_warning", cred != nil && cred.Authenticator.CloneWarning)
		web.WriteError(w, r, errs.Unauthorized("PASSKEY_LOGIN_FAILED", "the passkey could not be verified"))
		return
	}
	if err := p.cfg.Store.UpdateCredential(ctx, acct.Handle, *cred); err != nil {
		p.cfg.Logger.Error("webauthn: updating the credential counter failed", "error", err)
	}
	id, err := p.cfg.Mapper(ctx, security.Principal{Provider: "webauthn", Subject: acct.Subject, Name: acct.DisplayName})
	if err != nil {
		web.WriteError(w, r, errs.Forbidden("LOGIN_REFUSED", "this account may not sign in"))
		return
	}
	fields, err := p.cfg.Establisher.Establish(w, r, id)
	if err != nil {
		web.WriteError(w, r, errs.Internal(err))
		return
	}
	p.cfg.Logger.Info("webauthn: passkey login", "subject", id.Subject)
	security.WriteEstablished(w, r, fields)
}
