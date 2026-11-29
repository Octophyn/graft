package authserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

// Config configures the authorization server.
type Config struct {
	// Issuer is the server's public URL (https://auth.example.com, with any
	// context path). It is the iss of every token.
	Issuer string
	// Path is the route prefix of the endpoints (default "/oauth"): /authorize,
	// /token, /introspect, /revoke and /jwks.json under it. The discovery documents
	// are served under the issuer's path at /.well-known/.
	Path string
	// Keys sign tokens: the first signs, all are published, so a new key can be
	// added first and the old one dropped after its tokens have expired.
	Keys []SigningKey
	// Clients looks clients up. Required.
	Clients ClientStore
	// Codes and Refresh keep authorization codes and refresh tokens; default: in
	// memory (one instance, lost on restart).
	Codes   CodeStore
	Refresh RefreshStore
	// Authenticate returns the signed-in user for an /authorize request. When
	// nobody is signed in it must answer the request itself (usually a redirect to
	// your login page) and return ok=false. See SessionLogin.
	Authenticate func(w http.ResponseWriter, r *http.Request) (id graft.Identity, ok bool)
	// Consent asks the user to approve a third-party client. It returns
	// approved=true to continue, or done=false after writing its own response (a
	// consent page that sends the user back to /authorize). Without it only
	// clients marked FirstParty can use the authorization-code grant.
	Consent func(w http.ResponseWriter, r *http.Request, id graft.Identity, c Client, scopes []string) (approved, done bool)
	// Claims adds claims to access tokens for a grant (tenant, plan, ...). It
	// cannot replace the registered claims (iss, sub, aud, exp, scope, ...).
	Claims func(ctx context.Context, g Grant, c Client) (map[string]any, error)
	// Lifetimes (defaults: access 10m, refresh 720h, code 60s, id token 10m).
	AccessTTL, RefreshTTL, CodeTTL, IDTokenTTL time.Duration
	// Insecure allows an http:// issuer (local development only).
	Insecure bool
	Logger   *slog.Logger
}

// Server is the authorization server. It implements security.Flow.
type Server struct {
	cfg Config
	now func() time.Time
}

// New validates cfg and returns the server. Register it with security.WithFlows.
func New(cfg Config) (*Server, error) {
	u, err := url.Parse(cfg.Issuer)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(cfg.Insecure && u.Scheme == "http")) {
		return nil, fmt.Errorf("authserver: issuer %q must be an https:// URL", cfg.Issuer)
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if len(cfg.Keys) == 0 {
		return nil, errors.New("authserver: at least one signing key is required (GenerateKey)")
	}
	if cfg.Clients == nil || cfg.Authenticate == nil {
		return nil, errors.New("authserver: Clients and Authenticate are required")
	}
	if cfg.Path == "" {
		cfg.Path = "/oauth"
	}
	cfg.Path = "/" + strings.Trim(cfg.Path, "/")
	if cfg.Codes == nil || cfg.Refresh == nil {
		m := NewMemoryStore()
		if cfg.Codes == nil {
			cfg.Codes = m
		}
		if cfg.Refresh == nil {
			cfg.Refresh = m.Refresh()
		}
	}
	for d, def := range map[*time.Duration]time.Duration{&cfg.AccessTTL: 10 * time.Minute, &cfg.RefreshTTL: 720 * time.Hour, &cfg.CodeTTL: time.Minute, &cfg.IDTokenTTL: 10 * time.Minute} {
		if *d <= 0 {
			*d = def
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Server{cfg: cfg, now: time.Now}, nil
}

// Name implements security.Flow.
func (s *Server) Name() string { return "authserver" }

// Mount implements security.Flow.
func (s *Server) Mount(r *web.Router) error {
	p := s.cfg.Path
	r.HandleFunc("GET "+p+"/authorize", s.authorize)
	r.HandleFunc("POST "+p+"/token", s.token)
	r.HandleFunc("POST "+p+"/introspect", s.introspect)
	r.HandleFunc("POST "+p+"/revoke", s.revoke)
	r.HandleFunc("GET "+p+"/jwks.json", s.jwks)
	base := ""
	if u, err := url.Parse(s.cfg.Issuer); err == nil {
		base = strings.TrimRight(u.Path, "/")
	}
	r.HandleFunc("GET "+base+"/.well-known/openid-configuration", s.discovery)
	r.HandleFunc("GET "+base+"/.well-known/oauth-authorization-server", s.discovery)
	return nil
}

func bigInt(b []byte) *big.Int { return new(big.Int).SetBytes(b) }

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b64(b)
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return b64(h[:])
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	e := s.cfg.Issuer + s.cfg.Path
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer": s.cfg.Issuer, "authorization_endpoint": e + "/authorize", "token_endpoint": e + "/token",
		"introspection_endpoint": e + "/introspect", "revocation_endpoint": e + "/revoke", "jwks_uri": e + "/jwks.json",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token", "client_credentials"},
		"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"ES256"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_basic", "client_secret_post", "none"},
		"authorization_response_iss_parameter_supported": true,
	})
}

func (s *Server) jwks(w http.ResponseWriter, r *http.Request) {
	keys := make([]map[string]string, 0, len(s.cfg.Keys))
	for _, k := range s.cfg.Keys {
		keys = append(keys, k.jwk())
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}

// standardScope are the OpenID Connect scopes every authorization-code client may request.
var standardScope = map[string]bool{"openid": true, "profile": true, "email": true, "offline_access": true}

// ---- /authorize

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, ok, err := s.cfg.Clients.Client(r.Context(), q.Get("client_id"))
	if err != nil {
		web.WriteError(w, r, errs.Unavailable("CLIENT_STORE", "try again shortly"))
		return
	}
	redirect := q.Get("redirect_uri")
	// Until the client and redirect URI are proven, errors are shown, never redirected.
	if !ok || !c.allows("authorization_code") || redirect == "" || !slices.Contains(c.RedirectURIs, redirect) {
		web.WriteError(w, r, errs.BadRequest("OAUTH_INVALID_CLIENT", "unknown client or redirect_uri"))
		return
	}
	fail := func(code, desc string) {
		u, _ := url.Parse(redirect)
		v := u.Query()
		v.Set("error", code)
		v.Set("error_description", desc)
		if st := q.Get("state"); st != "" {
			v.Set("state", st)
		}
		v.Set("iss", s.cfg.Issuer)
		u.RawQuery = v.Encode()
		noStore(w)
		http.Redirect(w, r, u.String(), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		fail("unsupported_response_type", "only response_type=code is supported")
		return
	}
	if q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 {
		fail("invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}
	scopes := strings.Fields(q.Get("scope"))
	for _, sc := range scopes {
		if !standardScope[sc] && !slices.Contains(c.Scopes, sc) {
			fail("invalid_scope", "scope "+sc+" is not allowed for this client")
			return
		}
	}
	id, ok := s.cfg.Authenticate(w, r)
	if !ok {
		return
	}
	if id.Subject == "" {
		web.WriteError(w, r, errs.Unauthorized("UNAUTHENTICATED", "authentication is required"))
		return
	}
	if !c.FirstParty {
		if s.cfg.Consent == nil {
			fail("access_denied", "this client needs the user's consent, which is not configured")
			return
		}
		approved, done := s.cfg.Consent(w, r, id, c, scopes)
		if !done {
			return
		}
		if !approved {
			fail("access_denied", "the user denied the request")
			return
		}
	}
	code := random(32)
	g := Grant{ClientID: c.ID, Subject: id.Subject, Roles: id.Roles, Claims: id.Claims, Scopes: scopes, RedirectURI: redirect,
		Challenge: q.Get("code_challenge"), Nonce: q.Get("nonce"), AuthTime: s.now(), Expires: s.now().Add(s.cfg.CodeTTL)}
	if err := s.cfg.Codes.Put(r.Context(), digest(code), g); err != nil {
		fail("server_error", "could not issue a code")
		return
	}
	u, _ := url.Parse(redirect)
	v := u.Query()
	v.Set("code", code)
	if st := q.Get("state"); st != "" {
		v.Set("state", st)
	}
	v.Set("iss", s.cfg.Issuer)
	u.RawQuery = v.Encode()
	noStore(w)
	s.cfg.Logger.Info("authserver: code issued", "client", c.ID, "subject", id.Subject)
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// SessionLogin returns an Authenticate function for Config that recognises the
// user by a security session and otherwise redirects to loginURL with
// ?return_to= set to the pending authorization request.
func SessionLogin(sessions *security.Sessions, loginURL string) func(http.ResponseWriter, *http.Request) (graft.Identity, bool) {
	auth := sessions.Authenticator()
	return func(w http.ResponseWriter, r *http.Request) (graft.Identity, bool) {
		if id, ok, err := auth.Authenticate(r); err == nil && ok {
			return id, true
		}
		noStore(w)
		http.Redirect(w, r, loginURL+"?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return graft.Identity{}, false
	}
}

// ---- /token

type tokenError struct {
	status int
	code   string
	desc   string
}

func (s *Server) writeErr(w http.ResponseWriter, e tokenError) {
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	if e.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
	}
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": e.code, "error_description": e.desc})
}

// authenticateClient reads client credentials from Basic or the form.
func (s *Server) authenticateClient(r *http.Request) (Client, *tokenError) {
	id, secret, basic := r.BasicAuth()
	if basic {
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
	} else {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	bad := &tokenError{http.StatusUnauthorized, "invalid_client", "client authentication failed"}
	if id == "" {
		return Client{}, bad
	}
	c, ok, err := s.cfg.Clients.Client(r.Context(), id)
	if err != nil {
		return Client{}, &tokenError{http.StatusServiceUnavailable, "temporarily_unavailable", "try again shortly"}
	}
	if !ok {
		return Client{}, bad
	}
	if !c.public() && !c.checkSecret(secret) {
		return Client{}, bad
	}
	if c.public() && secret != "" {
		return Client{}, bad
	}
	return c, nil
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.writeErr(w, tokenError{400, "invalid_request", "malformed request"})
		return
	}
	c, terr := s.authenticateClient(r)
	if terr != nil {
		s.writeErr(w, *terr)
		return
	}
	var resp map[string]any
	switch gt := r.PostForm.Get("grant_type"); {
	case !c.allows(gt):
		terr = &tokenError{400, "unauthorized_client", "the client may not use this grant type"}
	case gt == "authorization_code":
		resp, terr = s.codeGrant(r, c)
	case gt == "refresh_token":
		resp, terr = s.refreshGrant(r, c)
	case gt == "client_credentials":
		resp, terr = s.credentialsGrant(r, c)
	default:
		terr = &tokenError{400, "unsupported_grant_type", "unsupported grant_type"}
	}
	if terr != nil {
		s.writeErr(w, *terr)
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) codeGrant(r *http.Request, c Client) (map[string]any, *tokenError) {
	invalid := &tokenError{400, "invalid_grant", "the code is invalid, expired or already used"}
	code, verifier := r.PostForm.Get("code"), r.PostForm.Get("code_verifier")
	g, ok, err := s.cfg.Codes.Take(r.Context(), digest(code))
	if err != nil {
		return nil, &tokenError{503, "temporarily_unavailable", "try again shortly"}
	}
	if !ok || g.ClientID != c.ID || g.RedirectURI != r.PostForm.Get("redirect_uri") {
		return nil, invalid
	}
	if len(verifier) < 43 || len(verifier) > 128 || subtle.ConstantTimeCompare([]byte(digest(verifier)), []byte(g.Challenge)) != 1 {
		return nil, &tokenError{400, "invalid_grant", "PKCE verification failed"}
	}
	g.Family = random(16)
	return s.issue(r.Context(), c, g, true)
}

func (s *Server) refreshGrant(r *http.Request, c Client) (map[string]any, *tokenError) {
	invalid := &tokenError{400, "invalid_grant", "the refresh token is invalid, expired or revoked"}
	key := digest(r.PostForm.Get("refresh_token"))
	g, res, err := s.cfg.Refresh.Rotate(r.Context(), key, c.ID)
	if err != nil {
		return nil, &tokenError{503, "temporarily_unavailable", "try again shortly"}
	}
	switch {
	case res == RefreshReused:
		_ = s.cfg.Refresh.RevokeFamily(r.Context(), g.Family)
		s.cfg.Logger.Warn("authserver: refresh token reuse; family revoked", "client", g.ClientID, "subject", g.Subject)
		return nil, invalid
	case res != RefreshOK || g.ClientID != c.ID:
		return nil, invalid
	}
	if want := strings.Fields(r.PostForm.Get("scope")); len(want) > 0 { // may only narrow
		for _, sc := range want {
			if !slices.Contains(g.Scopes, sc) {
				return nil, &tokenError{400, "invalid_scope", "scope " + sc + " was not granted"}
			}
		}
		g.Scopes = want
	}
	return s.issue(r.Context(), c, g, false)
}

func (s *Server) credentialsGrant(r *http.Request, c Client) (map[string]any, *tokenError) {
	if c.public() {
		return nil, &tokenError{400, "unauthorized_client", "a public client cannot use client credentials"}
	}
	scopes := strings.Fields(r.PostForm.Get("scope"))
	if len(scopes) == 0 {
		scopes = c.Scopes
	}
	for _, sc := range scopes {
		if !slices.Contains(c.Scopes, sc) {
			return nil, &tokenError{400, "invalid_scope", "scope " + sc + " is not allowed for this client"}
		}
	}
	return s.issue(r.Context(), c, Grant{ClientID: c.ID, Subject: c.ID, Scopes: scopes, Family: ""}, false)
}

// issue mints the tokens for a grant. withID adds an ID token (first
// authorization-code exchange); refresh tokens are issued when the client may
// use them and the grant is a user grant.
func (s *Server) issue(ctx context.Context, c Client, g Grant, withID bool) (map[string]any, *tokenError) {
	now := s.now()
	claims := map[string]any{}
	if s.cfg.Claims != nil {
		extra, err := s.cfg.Claims(ctx, g, c)
		if err != nil {
			return nil, &tokenError{400, "access_denied", "the grant cannot be issued"}
		}
		for k, v := range extra {
			claims[k] = v
		}
	}
	aud := c.Audience
	if len(aud) == 0 {
		aud = []string{c.ID}
	}
	for k, v := range map[string]any{"iss": s.cfg.Issuer, "sub": g.Subject, "aud": aud, "client_id": c.ID, "scope": strings.Join(g.Scopes, " "),
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(s.cfg.AccessTTL).Unix(), "jti": random(12)} {
		claims[k] = v
	}
	if len(g.Roles) > 0 {
		claims["roles"] = g.Roles
	}
	at, err := s.sign(claims)
	if err != nil {
		return nil, &tokenError{500, "server_error", "could not sign the token"}
	}
	resp := map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": int(s.cfg.AccessTTL.Seconds()), "scope": strings.Join(g.Scopes, " ")}
	if g.Family != "" && c.allows("refresh_token") {
		rt := random(32)
		next := g
		next.Expires = now.Add(s.cfg.RefreshTTL)
		if err := s.cfg.Refresh.Put(ctx, digest(rt), next); err != nil {
			return nil, &tokenError{500, "server_error", "could not issue a refresh token"}
		}
		resp["refresh_token"] = rt
	}
	if withID && slices.Contains(g.Scopes, "openid") {
		idc := map[string]any{"iss": s.cfg.Issuer, "sub": g.Subject, "aud": c.ID, "iat": now.Unix(), "exp": now.Add(s.cfg.IDTokenTTL).Unix(),
			"auth_time": g.AuthTime.Unix()}
		if g.Nonce != "" {
			idc["nonce"] = g.Nonce
		}
		for scope, names := range map[string][]string{"email": {"email", "email_verified"}, "profile": {"name"}} {
			if slices.Contains(g.Scopes, scope) {
				for _, n := range names {
					if v, ok := g.Claims[n]; ok {
						idc[n] = v
					}
				}
			}
		}
		if resp["id_token"], err = s.sign(idc); err != nil {
			return nil, &tokenError{500, "server_error", "could not sign the id token"}
		}
	}
	s.cfg.Logger.Info("authserver: tokens issued", "client", c.ID, "subject", g.Subject)
	return resp, nil
}

// ---- /introspect and /revoke

func (s *Server) introspect(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.writeErr(w, tokenError{400, "invalid_request", "malformed request"})
		return
	}
	if _, terr := s.authenticateClient(r); terr != nil {
		s.writeErr(w, *terr)
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "application/json")
	c, err := s.verify(r.PostForm.Get("token"))
	if err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
		return
	}
	c["active"], c["token_type"] = true, "Bearer"
	_ = json.NewEncoder(w).Encode(c)
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.writeErr(w, tokenError{400, "invalid_request", "malformed request"})
		return
	}
	if _, terr := s.authenticateClient(r); terr != nil {
		s.writeErr(w, *terr)
		return
	}
	// RFC 7009: answer 200 whether or not the token existed. Only refresh tokens
	// can be revoked; access tokens are stateless and expire on their own.
	_ = s.cfg.Refresh.Revoke(r.Context(), digest(r.PostForm.Get("token")))
	noStore(w)
	w.WriteHeader(http.StatusOK)
}

var _ security.Flow = (*Server)(nil)
