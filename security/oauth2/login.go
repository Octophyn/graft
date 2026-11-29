package oauth2

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

// LoginConfig configures the login flow.
type LoginConfig struct {
	// Providers are the identity providers offered.
	Providers []*Provider
	// BaseURL is the public URL of this service as the browser sees it
	// (https://app.example.com, including any context path). Callback URLs, which
	// you register with each provider, are BaseURL + Path + "/callback/{name}".
	BaseURL string
	// Path is the route prefix (default "/oauth2"): GET {Path}/login/{name} starts
	// a login and GET {Path}/callback/{name} completes it.
	Path string
	// StateKey signs the short-lived cookie that carries state, nonce and the
	// PKCE verifier between the redirect and the callback (at least 32 random
	// bytes; the same on every replica).
	StateKey []byte
	// Establisher signs the user in once the provider has vouched for them (for
	// example security.SessionEstablisher). Required.
	Establisher security.Establisher
	// Mapper decides who the user is locally: look them up, create the account,
	// link it, assign roles, or refuse by returning an error. Default:
	// security.DefaultIdentityMapper.
	Mapper security.IdentityMapper
	// SuccessRedirect is where the browser goes after login unless the login
	// request carried a valid return_to (default "/"). Set it empty with
	// JSONResponse to answer with JSON instead.
	SuccessRedirect string
	// JSONResponse answers the callback with the establisher's fields as JSON
	// instead of redirecting (for a single-page app that handles the callback).
	JSONResponse bool
	// AllowedRedirects are absolute origins ("https://app.example.com") that
	// return_to may point at. Relative paths are always allowed; anything else is
	// ignored, so the login cannot be turned into an open redirect.
	AllowedRedirects []string
	// Insecure allows an http:// BaseURL and a state cookie without Secure (local
	// development only).
	Insecure bool
	// Client is the HTTP client for provider calls (default: 10s timeout).
	Client *http.Client
	// Logger receives login events (default slog.Default()).
	Logger *slog.Logger
}

// Login is the OAuth 2.0 / OpenID Connect login flow (authorization code with
// PKCE). It implements security.Flow.
type Login struct {
	cfg       LoginConfig
	byName    map[string]*Provider
	allowed   map[string]bool
	now       func() time.Time
	cookieTTL time.Duration
}

const stateCookie = "graft_oauth"

// NewLogin validates cfg and returns the flow. Register it with
// security.WithFlows.
func NewLogin(cfg LoginConfig) (*Login, error) {
	if len(cfg.Providers) == 0 {
		return nil, errors.New("oauth2: no providers configured")
	}
	if cfg.Establisher == nil {
		return nil, errors.New("oauth2: an Establisher is required")
	}
	if len(cfg.StateKey) < 32 {
		return nil, errors.New("oauth2: StateKey must be at least 32 bytes")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(cfg.Insecure && u.Scheme == "http")) {
		return nil, fmt.Errorf("oauth2: BaseURL %q must be an https:// URL (Insecure allows http for development)", cfg.BaseURL)
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Path == "" {
		cfg.Path = "/oauth2"
	}
	cfg.Path = "/" + strings.Trim(cfg.Path, "/")
	if cfg.Mapper == nil {
		cfg.Mapper = security.DefaultIdentityMapper
	}
	if cfg.SuccessRedirect == "" {
		cfg.SuccessRedirect = "/"
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	l := &Login{cfg: cfg, byName: map[string]*Provider{}, allowed: map[string]bool{}, now: time.Now, cookieTTL: 10 * time.Minute}
	for _, p := range cfg.Providers {
		if err := p.validate(); err != nil {
			return nil, err
		}
		if l.byName[p.Name] != nil {
			return nil, fmt.Errorf("oauth2: provider %q is configured twice", p.Name)
		}
		l.byName[p.Name] = p
	}
	for _, o := range cfg.AllowedRedirects {
		ou, err := url.Parse(o)
		if err != nil || ou.Scheme == "" || ou.Host == "" || (ou.Path != "" && ou.Path != "/") {
			return nil, fmt.Errorf("oauth2: allowed redirect %q must look like https://host[:port]", o)
		}
		l.allowed[strings.ToLower(ou.Scheme+"://"+ou.Host)] = true
	}
	return l, nil
}

// Name implements security.Flow.
func (l *Login) Name() string { return "oauth2" }

// Mount implements security.Flow.
func (l *Login) Mount(r *web.Router) error {
	r.HandleFunc("GET "+l.cfg.Path+"/login/{provider}", l.login)
	r.HandleFunc("GET "+l.cfg.Path+"/callback/{provider}", l.callback)
	return nil
}

func (l *Login) redirectURI(p *Provider) string {
	return l.cfg.BaseURL + l.cfg.Path + "/callback/" + p.Name
}

type flowState struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Return   string `json:"r"`
	Expires  int64  `json:"e"`
}

func random(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (l *Login) sign(payload []byte) string {
	m := hmac.New(sha256.New, l.cfg.StateKey)
	m.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (l *Login) unsign(v string) ([]byte, bool) {
	a, b, ok := strings.Cut(v, ".")
	if !ok {
		return nil, false
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(a)
	mac, err2 := base64.RawURLEncoding.DecodeString(b)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	m := hmac.New(sha256.New, l.cfg.StateKey)
	m.Write(payload)
	return payload, hmac.Equal(mac, m.Sum(nil))
}

func (l *Login) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: value, Path: l.cfg.Path, MaxAge: maxAge,
		HttpOnly: true, Secure: !l.cfg.Insecure, SameSite: http.SameSiteLaxMode})
}

func fail(w http.ResponseWriter, r *http.Request, e *errs.Error) { web.WriteError(w, r, e) }

func (l *Login) login(w http.ResponseWriter, r *http.Request) {
	p := l.byName[r.PathValue("provider")]
	if p == nil {
		fail(w, r, errs.NotFound("OAUTH_UNKNOWN_PROVIDER", "unknown login provider"))
		return
	}
	ep, err := p.resolve(r.Context(), l.cfg.Client)
	if err != nil {
		l.cfg.Logger.Error("oauth2: provider unavailable", "provider", p.Name, "error", err)
		fail(w, r, errs.Unavailable("OAUTH_PROVIDER_UNAVAILABLE", "the login provider is unavailable; try again shortly"))
		return
	}
	st := flowState{Provider: p.Name, Return: l.safeReturn(r.URL.Query().Get("return_to")), Expires: l.now().Add(l.cookieTTL).Unix()}
	var challenge string
	for _, f := range []*string{&st.State, &st.Nonce, &st.Verifier} {
		if *f, err = random(32); err != nil {
			fail(w, r, errs.Internal(err))
			return
		}
	}
	q := url.Values{"response_type": {"code"}, "client_id": {p.ClientID}, "redirect_uri": {l.redirectURI(p)},
		"scope": {strings.Join(p.scopes(), " ")}, "state": {st.State}}
	if p.isOIDC() {
		q.Set("nonce", st.Nonce)
	}
	if !p.DisablePKCE {
		sum := sha256.Sum256([]byte(st.Verifier))
		challenge = base64.RawURLEncoding.EncodeToString(sum[:])
		q.Set("code_challenge", challenge)
		q.Set("code_challenge_method", "S256")
	}
	for k, v := range p.AuthParams {
		q.Set(k, v)
	}
	raw, _ := json.Marshal(st)
	l.setCookie(w, l.sign(raw), int(l.cookieTTL.Seconds()))
	sep := "?"
	if strings.Contains(ep.auth, "?") {
		sep = "&"
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, ep.auth+sep+q.Encode(), http.StatusFound)
}

// safeReturn accepts a relative path or an allowed absolute origin, else "".
func (l *Login) safeReturn(v string) string {
	// No control characters at all, not just CR/LF: browsers drop tabs and
	// newlines from URLs, so "/\t/evil.example" would become "//evil.example".
	// No backslash either: some browsers read it as a slash.
	if v == "" || len(v) > 2048 || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) {
		return ""
	}
	if strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") {
		return v
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || !l.allowed[strings.ToLower(u.Scheme+"://"+u.Host)] {
		return ""
	}
	return v
}

func (l *Login) callback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := l.byName[r.PathValue("provider")]
	if p == nil {
		fail(w, r, errs.NotFound("OAUTH_UNKNOWN_PROVIDER", "unknown login provider"))
		return
	}
	c, err := r.Cookie(stateCookie)
	l.setCookie(w, "", -1) // a login attempt is single-use
	if err != nil {
		fail(w, r, errs.BadRequest("OAUTH_STATE_MISSING", "the login session expired or cookies are blocked; start again"))
		return
	}
	var st flowState
	raw, ok := l.unsign(c.Value)
	if !ok || json.Unmarshal(raw, &st) != nil || st.Provider != p.Name || l.now().Unix() > st.Expires ||
		subtle.ConstantTimeCompare([]byte(st.State), []byte(r.URL.Query().Get("state"))) != 1 {
		l.cfg.Logger.Warn("oauth2: state check failed", "provider", p.Name)
		fail(w, r, errs.BadRequest("OAUTH_STATE_INVALID", "the login response did not match the login request; start again"))
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		l.cfg.Logger.Info("oauth2: provider refused the login", "provider", p.Name, "error", e)
		fail(w, r, errs.Unauthorized("OAUTH_DENIED", "the login was not completed"))
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		fail(w, r, errs.BadRequest("OAUTH_CODE_MISSING", "the login response carried no code"))
		return
	}
	pr, err := l.exchange(ctx, p, code, st)
	if err != nil {
		l.cfg.Logger.Warn("oauth2: login failed", "provider", p.Name, "error", err)
		fail(w, r, errs.Unauthorized("OAUTH_LOGIN_FAILED", "the login could not be verified"))
		return
	}
	id, err := l.cfg.Mapper(ctx, pr)
	if err != nil {
		l.cfg.Logger.Info("oauth2: login refused by the identity mapper", "provider", p.Name, "subject", pr.Subject, "error", err)
		fail(w, r, errs.Forbidden("OAUTH_LOGIN_REFUSED", "this account may not sign in"))
		return
	}
	fields, err := l.cfg.Establisher.Establish(w, r, id)
	if err != nil {
		l.cfg.Logger.Error("oauth2: establishing the login failed", "error", err)
		fail(w, r, errs.Internal(err))
		return
	}
	l.cfg.Logger.Info("oauth2: login", "provider", p.Name, "subject", id.Subject)
	if l.cfg.JSONResponse {
		security.WriteEstablished(w, r, fields)
		return
	}
	dest := st.Return
	if dest == "" {
		dest = l.cfg.SuccessRedirect
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, dest, http.StatusFound)
}

// exchange trades the code for tokens and returns the verified principal.
func (l *Login) exchange(ctx context.Context, p *Provider, code string, st flowState) (security.Principal, error) {
	ep, err := p.resolve(ctx, l.cfg.Client)
	if err != nil {
		return security.Principal{}, err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {l.redirectURI(p)}}
	if !p.DisablePKCE {
		form["code_verifier"] = []string{st.Verifier}
	}
	tok, err := requestToken(ctx, l.cfg.Client, ep.token, p.ClientID, p.ClientSecret, p.AuthStyle, form)
	if err != nil {
		return security.Principal{}, err
	}
	claims := map[string]any{}
	if p.isOIDC() {
		if tok.IDToken == "" {
			return security.Principal{}, errors.New("the provider returned no id_token")
		}
		c, err := p.verifier.Verify(ctx, tok.IDToken)
		if err != nil {
			return security.Principal{}, fmt.Errorf("id_token: %w", err)
		}
		if n, _ := c["nonce"].(string); subtle.ConstantTimeCompare([]byte(n), []byte(st.Nonce)) != 1 {
			return security.Principal{}, errors.New("id_token nonce mismatch")
		}
		claims = c
	}
	if ep.userinfo != "" {
		ui, err := l.userinfo(ctx, ep.userinfo, tok.AccessToken)
		if err != nil {
			if !p.isOIDC() {
				return security.Principal{}, err
			}
			l.cfg.Logger.Warn("oauth2: userinfo failed; using the id_token only", "provider", p.Name, "error", err)
		} else {
			if sub, _ := claims["sub"].(string); sub != "" {
				if usub, _ := ui["sub"].(string); usub != sub {
					return security.Principal{}, errors.New("userinfo subject does not match the id_token")
				}
			}
			for k, v := range ui {
				if _, have := claims[k]; !have {
					claims[k] = v
				}
			}
		}
	}
	mapf := p.Map
	if mapf == nil {
		mapf = defaultMap
	}
	pr, err := mapf(claims)
	if err != nil {
		return security.Principal{}, err
	}
	if pr.Subject == "" {
		return security.Principal{}, errors.New("the provider returned no subject")
	}
	pr.Provider = p.Name
	return pr, nil
}

func (l *Login) userinfo(ctx context.Context, u, access string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	res, err := l.cfg.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("userinfo: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo answered %d", res.StatusCode)
	}
	var m map[string]any
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("userinfo: %w", err)
	}
	return m, nil
}
