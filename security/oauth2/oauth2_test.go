package oauth2

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

// fakeIdP is a minimal OpenID provider that signs real ES256 ID tokens.
type fakeIdP struct {
	srv       *httptest.Server
	key       *ecdsa.PrivateKey
	codes     map[string]codeInfo
	badNonce  bool
	tokenHits atomic.Int32
}

type codeInfo struct{ challenge, nonce, redirect string }

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func newIdP(t *testing.T) *fakeIdP {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p := &fakeIdP{key: k, codes: map[string]codeInfo{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize",
			"token_endpoint": p.srv.URL + "/token", "jwks_uri": p.srv.URL + "/jwks", "userinfo_endpoint": p.srv.URL + "/userinfo"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		x, y := k.PublicKey.X.FillBytes(make([]byte, 32)), k.PublicKey.Y.FillBytes(make([]byte, 32))
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "EC", "crv": "P-256", "kid": "k1", "alg": "ES256", "use": "sig", "x": b64(x), "y": b64(y)}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		p.tokenHits.Add(1)
		r.ParseForm()
		if r.Form.Get("grant_type") == "client_credentials" {
			if u, pw, _ := r.BasicAuth(); u != "cid" || pw != "sec" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"access_token": "cc-" + r.Form.Get("scope"), "token_type": "Bearer", "expires_in": 3600})
			return
		}
		if r.Form.Get("grant_type") == "refresh_token" {
			json.NewEncoder(w).Encode(map[string]any{"access_token": "refreshed", "refresh_token": "r2", "expires_in": 3600})
			return
		}
		ci, ok := p.codes[r.Form.Get("code")]
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || ci.redirect != r.Form.Get("redirect_uri") || ci.challenge != b64(sum[:]) {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		delete(p.codes, r.Form.Get("code"))
		nonce := ci.nonce
		if p.badNonce {
			nonce = "other"
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600,
			"id_token": p.sign(map[string]any{"iss": p.srv.URL, "aud": "cid", "sub": "u-42", "email": "ann@example.com", "email_verified": true,
				"nonce": nonce, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()})})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"sub": "u-42", "name": "Ann"})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakeIdP) sign(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	r, s, _ := ecdsa.Sign(rand.Reader, p.key, sum[:])
	sig := append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return in + "." + b64(sig)
}

// authorize plays the browser at the provider: it approves and returns the callback URL.
func (p *fakeIdP) authorize(t *testing.T, authURL string) string {
	t.Helper()
	u, _ := url.Parse(authURL)
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" || q.Get("state") == "" {
		t.Fatalf("authorization request lacks pkce/nonce/state: %s", authURL)
	}
	code := "code-" + q.Get("state")[:6]
	p.codes[code] = codeInfo{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: q.Get("redirect_uri")}
	return q.Get("redirect_uri") + "?code=" + code + "&state=" + url.QueryEscape(q.Get("state"))
}

type env struct {
	router *web.Router
	idp    *fakeIdP
	sess   *security.Sessions
	login  *Login
}

func newEnv(t *testing.T, mut func(*LoginConfig)) *env {
	t.Helper()
	idp := newIdP(t)
	sess, err := security.NewSessions(security.SessionConfig{Enabled: true, CookieName: "sid", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	prov := OIDC("idp", idp.srv.URL, "cid", "sec")
	prov.AllowInsecure = true
	cfg := LoginConfig{Providers: []*Provider{prov}, BaseURL: "http://app.test", Insecure: true, StateKey: []byte(strings.Repeat("k", 32)),
		Establisher: security.SessionEstablisher(sess), Logger: slog.New(slog.DiscardHandler)}
	if mut != nil {
		mut(&cfg)
	}
	l, err := NewLogin(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := web.NewRouter()
	if err := l.Mount(r); err != nil {
		t.Fatal(err)
	}
	return &env{r, idp, sess, l}
}

func (e *env) do(method, target string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func TestLoginHappyPath(t *testing.T) {
	e := newEnv(t, nil)
	rec := e.do("GET", "/oauth2/login/idp?return_to=/dashboard", nil)
	if rec.Code != 302 {
		t.Fatalf("login start: %d %s", rec.Code, rec.Body)
	}
	state := rec.Result().Cookies()
	cb := e.idp.authorize(t, rec.Header().Get("Location"))
	u, _ := url.Parse(cb)
	rec = e.do("GET", u.Path+"?"+u.RawQuery, state)
	if rec.Code != 302 || rec.Header().Get("Location") != "/dashboard" {
		t.Fatalf("callback: %d loc=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	var sid *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sid" {
			sid = c
		}
	}
	if sid == nil {
		t.Fatal("no session cookie after login")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(sid)
	id, ok, err := e.sess.Authenticator().Authenticate(r)
	if err != nil || !ok || id.Subject != "idp:u-42" || id.Claims["email"] != "ann@example.com" || id.Claims["name"] != "Ann" {
		t.Fatalf("identity: %+v ok=%v err=%v", id, ok, err)
	}
}

func TestLoginRejections(t *testing.T) {
	e := newEnv(t, nil)
	start := func() ([]*http.Cookie, string) {
		rec := e.do("GET", "/oauth2/login/idp", nil)
		return rec.Result().Cookies(), e.idp.authorize(t, rec.Header().Get("Location"))
	}
	path := func(cb string) string { u, _ := url.Parse(cb); return u.Path + "?" + u.RawQuery }

	cookies, cb := start()
	if rec := e.do("GET", path(cb)+"x", cookies); rec.Code != 400 { // tampered state
		t.Fatalf("bad state: %d", rec.Code)
	}
	if rec := e.do("GET", path(cb), nil); rec.Code != 400 { // no cookie (login CSRF / different browser)
		t.Fatalf("no cookie: %d", rec.Code)
	}
	bad := *cookies[0]
	bad.Value = bad.Value[:len(bad.Value)-3] + "AAA"
	if rec := e.do("GET", path(cb), []*http.Cookie{&bad}); rec.Code != 400 {
		t.Fatalf("forged cookie: %d", rec.Code)
	}
	e.idp.badNonce = true
	cookies, cb = start()
	if rec := e.do("GET", path(cb), cookies); rec.Code != 401 {
		t.Fatalf("nonce mismatch must fail: %d", rec.Code)
	}
	e.idp.badNonce = false
	if rec := e.do("GET", "/oauth2/login/nope", nil); rec.Code != 404 {
		t.Fatalf("unknown provider: %d", rec.Code)
	}
	if rec := e.do("GET", "/oauth2/callback/idp?error=access_denied&state=x", cookies); rec.Code == 302 {
		t.Fatal("provider error must not log in")
	}
}

func TestLoginReturnToAndMapper(t *testing.T) {
	e := newEnv(t, func(c *LoginConfig) {
		c.AllowedRedirects = []string{"https://front.example.com"}
		c.Mapper = func(_ context.Context, p security.Principal) (graft.Identity, error) {
			if p.Email != "ann@example.com" {
				return graft.Identity{}, http.ErrNoCookie
			}
			return graft.Identity{Subject: "local-1", Roles: []string{"member"}}, nil
		}
	})
	for target, want := range map[string]string{
		"https://front.example.com/app": "https://front.example.com/app",
		"https://evil.example.com/":     "/",
		"//evil.example.com":            "/",
		"/ok?x=1":                       "/ok?x=1",
	} {
		rec := e.do("GET", "/oauth2/login/idp?return_to="+url.QueryEscape(target), nil)
		cb, _ := url.Parse(e.idp.authorize(t, rec.Header().Get("Location")))
		rec2 := e.do("GET", cb.Path+"?"+cb.RawQuery, rec.Result().Cookies())
		if rec2.Header().Get("Location") != want {
			t.Errorf("return_to %q -> %q, want %q", target, rec2.Header().Get("Location"), want)
		}
	}
}

func TestLoginMapperRefusal(t *testing.T) {
	e := newEnv(t, func(c *LoginConfig) {
		c.Mapper = func(_ context.Context, p security.Principal) (graft.Identity, error) {
			return graft.Identity{}, http.ErrNoCookie
		}
	})
	rec := e.do("GET", "/oauth2/login/idp", nil)
	cb, _ := url.Parse(e.idp.authorize(t, rec.Header().Get("Location")))
	if rec2 := e.do("GET", cb.Path+"?"+cb.RawQuery, rec.Result().Cookies()); rec2.Code != 403 {
		t.Fatalf("refused mapper must give 403, got %d", rec2.Code)
	}
}

func TestConfigValidation(t *testing.T) {
	good := LoginConfig{Providers: []*Provider{GitHub("a", "b")}, BaseURL: "https://app", StateKey: make([]byte, 32), Establisher: security.EstablisherFunc(nil)}
	if _, err := NewLogin(good); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*LoginConfig){
		"http base":   func(c *LoginConfig) { c.BaseURL = "http://app" },
		"short key":   func(c *LoginConfig) { c.StateKey = make([]byte, 8) },
		"no est":      func(c *LoginConfig) { c.Establisher = nil },
		"no prov":     func(c *LoginConfig) { c.Providers = nil },
		"dup":         func(c *LoginConfig) { c.Providers = []*Provider{GitHub("a", "b"), GitHub("a", "b")} },
		"http issuer": func(c *LoginConfig) { c.Providers = []*Provider{OIDC("x", "http://idp", "a", "b")} },
	} {
		c := good
		mut(&c)
		if _, err := NewLogin(c); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestClientCredentialsAndTransport(t *testing.T) {
	idp := newIdP(t)
	src, err := ClientCredentials(ClientConfig{TokenURL: idp.srv.URL + "/token", ClientID: "cid", ClientSecret: "sec", Scopes: []string{"a", "b"}, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	var seen atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen.Store(r.Header.Get("Authorization")) }))
	defer api.Close()
	c := &http.Client{Transport: Transport(src, nil)}
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest("GET", api.URL, nil)
		req.Header.Set("Authorization", "stale")
		if _, err := c.Do(req); err != nil {
			t.Fatal(err)
		}
	}
	if seen.Load() != "Bearer cc-a b" {
		t.Fatalf("authorization = %v", seen.Load())
	}
	if idp.tokenHits.Load() != 1 {
		t.Fatalf("token should be cached: %d fetches", idp.tokenHits.Load())
	}
	if _, err := ClientCredentials(ClientConfig{TokenURL: "http://x", ClientID: "c"}); err == nil {
		t.Fatal("http token url must be refused")
	}
}

func TestRefreshTokenRotation(t *testing.T) {
	idp := newIdP(t)
	src, err := RefreshToken(ClientConfig{TokenURL: idp.srv.URL + "/token", ClientID: "cid", ClientSecret: "sec", AllowInsecure: true}, Token{RefreshToken: "r1"})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := src.Token(t.Context())
	if err != nil || tok.AccessToken != "refreshed" || tok.RefreshToken != "r2" {
		t.Fatalf("%+v %v", tok, err)
	}
}
