package authserver

import (
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk" // RFC 7636 appendix B

func challengeFor(v string) string { h := sha256.Sum256([]byte(v)); return b64(h[:]) }

type fixture struct {
	srv *Server
	web *httptest.Server
	r   *web.Router
}

func newFixture(t *testing.T, mut func(*Config)) *fixture {
	t.Helper()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Issuer: "http://auth.test", Insecure: true, Keys: []SigningKey{key}, Logger: slog.New(slog.DiscardHandler),
		Clients: StaticClients(
			Client{ID: "spa", RedirectURIs: []string{"https://app.test/cb"}, Scopes: []string{"orders:read"}, GrantTypes: []string{"authorization_code", "refresh_token"},
				Audience: []string{"orders-api"}, FirstParty: true},
			Client{ID: "svc", SecretHash: HashSecret("s3cret"), Scopes: []string{"jobs:run", "jobs:read"}, GrantTypes: []string{"client_credentials"}, Audience: []string{"jobs-api"}},
			Client{ID: "thirdparty", RedirectURIs: []string{"https://tp.test/cb"}, Scopes: []string{"orders:read"}, GrantTypes: []string{"authorization_code"}},
			Client{ID: "otherapp", RedirectURIs: []string{"https://other.test/cb"}, Scopes: []string{"orders:read"}, GrantTypes: []string{"authorization_code", "refresh_token"}},
		),
		Authenticate: func(w http.ResponseWriter, r *http.Request) (graft.Identity, bool) {
			if r.Header.Get("X-User") == "" {
				http.Redirect(w, r, "/login", http.StatusFound)
				return graft.Identity{}, false
			}
			return graft.Identity{Subject: r.Header.Get("X-User"), Roles: []string{"member"}, Claims: map[string]any{"email": "ann@app.test", "email_verified": true, "name": "Ann"}}, true
		}}
	if mut != nil {
		mut(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := web.NewRouter()
	if err := s.Mount(r); err != nil {
		t.Fatal(err)
	}
	return &fixture{s, httptest.NewServer(r), r}
}

func (f *fixture) do(method, path string, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.r.ServeHTTP(rec, req)
	return rec
}

func (f *fixture) authorizeURL(client, redirect, scope string, extra ...string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect}, "scope": {scope}, "state": {"st"},
		"code_challenge": {challengeFor(verifier)}, "code_challenge_method": {"S256"}, "nonce": {"n-1"}}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	return "/oauth/authorize?" + q.Encode()
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("not JSON (%d): %s", rec.Code, rec.Body)
	}
	return m
}

func (f *fixture) getCode(t *testing.T, scope string) string {
	t.Helper()
	rec := f.do("GET", f.authorizeURL("spa", "https://app.test/cb", scope), nil, map[string]string{"X-User": "ann"})
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if rec.Code != 302 || loc.Query().Get("code") == "" || loc.Query().Get("state") != "st" || loc.Query().Get("iss") != "http://auth.test" {
		t.Fatalf("authorize: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	return loc.Query().Get("code")
}

func TestAuthorizationCodeFlowVerifiedByResourceServer(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	code := f.getCode(t, "openid email orders:read")
	rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://app.test/cb"},
		"code_verifier": {verifier}, "client_id": {"spa"}}, nil)
	tok := decode(t, rec)
	if rec.Code != 200 || tok["access_token"] == nil || tok["refresh_token"] == nil || tok["id_token"] == nil {
		t.Fatalf("token: %d %v", rec.Code, tok)
	}
	// a resource server verifies the access token through the published JWKS, with Graft's own verifier
	v, err := security.NewTokenVerifier(security.JWTConfig{JWKSURL: f.web.URL + "/oauth/jwks.json", Issuer: "http://auth.test",
		Audience: []string{"orders-api"}, RequireExpiry: true, AllowInsecureJWKS: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := v.Verify(t.Context(), tok["access_token"].(string))
	if err != nil || claims["sub"] != "ann" || claims["scope"] != "openid email orders:read" || claims["client_id"] != "spa" {
		t.Fatalf("access token claims: %v err=%v", claims, err)
	}
	idv, _ := security.NewTokenVerifier(security.JWTConfig{JWKSURL: f.web.URL + "/oauth/jwks.json", Issuer: "http://auth.test",
		Audience: []string{"spa"}, RequireExpiry: true, AllowInsecureJWKS: true}, nil)
	idc, err := idv.Verify(t.Context(), tok["id_token"].(string))
	if err != nil || idc["nonce"] != "n-1" || idc["email"] != "ann@app.test" || idc["name"] != nil {
		t.Fatalf("id token: %v %v", idc, err)
	}
	// the code is single-use
	again := f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://app.test/cb"},
		"code_verifier": {verifier}, "client_id": {"spa"}}, nil)
	if again.Code != 400 || decode(t, again)["error"] != "invalid_grant" {
		t.Fatalf("code reuse: %d %s", again.Code, again.Body)
	}
}

func TestAuthorizeRejections(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	u := map[string]string{"X-User": "ann"}
	if rec := f.do("GET", f.authorizeURL("spa", "https://evil.test/cb", "orders:read"), nil, u); rec.Code != 400 || rec.Header().Get("Location") != "" {
		t.Fatalf("unregistered redirect must be shown, never followed: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := f.do("GET", f.authorizeURL("nobody", "https://app.test/cb", "orders:read"), nil, u); rec.Code != 400 {
		t.Fatalf("unknown client: %d", rec.Code)
	}
	for name, mod := range map[string][]string{"no pkce": {"code_challenge_method", "plain"}, "bad scope": {"scope", "admin:all"}, "bad type": {"response_type", "token"}} {
		rec := f.do("GET", f.authorizeURL("spa", "https://app.test/cb", "orders:read", mod...), nil, u)
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != 302 || loc.Query().Get("error") == "" || loc.Query().Get("code") != "" || loc.Query().Get("state") != "st" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if rec := f.do("GET", f.authorizeURL("spa", "https://app.test/cb", "orders:read"), nil, nil); rec.Header().Get("Location") != "/login" {
		t.Fatalf("anonymous user must be sent to login: %q", rec.Header().Get("Location"))
	}
	rec := f.do("GET", f.authorizeURL("thirdparty", "https://tp.test/cb", "orders:read"), nil, u)
	if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("error") != "access_denied" {
		t.Fatalf("third party without consent hook: %s", rec.Header().Get("Location"))
	}
}

func TestTokenEndpointRejections(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	exchange := func(code, ver, redirect string) *httptest.ResponseRecorder {
		return f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "code_verifier": {ver}, "client_id": {"spa"}}, nil)
	}
	if rec := exchange(f.getCode(t, "orders:read"), "wrong-verifier-wrong-verifier-wrong-verifier-xx", "https://app.test/cb"); rec.Code != 400 {
		t.Errorf("wrong PKCE verifier: %d", rec.Code)
	}
	if rec := exchange(f.getCode(t, "orders:read"), verifier, "https://app.test/other"); rec.Code != 400 {
		t.Errorf("redirect_uri mismatch: %d", rec.Code)
	}
	// a code issued to one client cannot be redeemed by another
	code := f.getCode(t, "orders:read")
	rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://tp.test/cb"}, "code_verifier": {verifier}, "client_id": {"thirdparty"}}, nil)
	if rec.Code != 400 {
		t.Errorf("code stolen by another client: %d", rec.Code)
	}
	// confidential clients must authenticate; a public client may not send a secret
	if rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"client_credentials"}, "client_id": {"svc"}, "client_secret": {"nope"}}, nil); rec.Code != 401 {
		t.Errorf("bad secret: %d", rec.Code)
	}
	if rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"client_credentials"}, "client_id": {"spa"}}, nil); rec.Code != 400 {
		t.Errorf("grant not allowed for the client: %d", rec.Code)
	}
	if rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"password"}, "client_id": {"spa"}}, nil); rec.Code != 400 {
		t.Errorf("password grant: %d", rec.Code)
	}
}

func TestClientCredentialsIntrospectRevoke(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	basic := map[string]string{"Authorization": "Basic " + b64std("svc:s3cret")}
	rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"client_credentials"}, "scope": {"jobs:run"}}, basic)
	tok := decode(t, rec)
	if rec.Code != 200 || tok["refresh_token"] != nil || tok["scope"] != "jobs:run" {
		t.Fatalf("client credentials: %d %v", rec.Code, tok)
	}
	if rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"client_credentials"}, "scope": {"orders:read"}}, basic); rec.Code != 400 {
		t.Errorf("scope outside the client's: %d", rec.Code)
	}
	in := f.do("POST", "/oauth/introspect", url.Values{"token": {tok["access_token"].(string)}}, basic)
	if m := decode(t, in); m["active"] != true || m["sub"] != "svc" {
		t.Fatalf("introspect: %v", m)
	}
	if m := decode(t, f.do("POST", "/oauth/introspect", url.Values{"token": {"garbage"}}, basic)); m["active"] != false {
		t.Fatalf("garbage must be inactive: %v", m)
	}
	if rec := f.do("POST", "/oauth/introspect", url.Values{"token": {tok["access_token"].(string)}}, nil); rec.Code != 401 {
		t.Errorf("introspection needs client authentication: %d", rec.Code)
	}
	// tampered token
	bad := tok["access_token"].(string)
	bad = bad[:len(bad)-4] + "AAAA"
	if m := decode(t, f.do("POST", "/oauth/introspect", url.Values{"token": {bad}}, basic)); m["active"] != false {
		t.Fatal("tampered token is active")
	}
}

func TestRefreshRotationAndReuseDetection(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	tok := decode(t, f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {f.getCode(t, "orders:read")},
		"redirect_uri": {"https://app.test/cb"}, "code_verifier": {verifier}, "client_id": {"spa"}}, nil))
	r1 := tok["refresh_token"].(string)
	refresh := func(rt string, extra ...string) *httptest.ResponseRecorder {
		v := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"spa"}}
		for i := 0; i+1 < len(extra); i += 2 {
			v.Set(extra[i], extra[i+1])
		}
		return f.do("POST", "/oauth/token", v, nil)
	}
	rec := refresh(r1)
	t2 := decode(t, rec)
	if rec.Code != 200 || t2["refresh_token"] == nil || t2["refresh_token"] == r1 {
		t.Fatalf("rotation: %d %v", rec.Code, t2)
	}
	r2 := t2["refresh_token"].(string)
	// presenting the first token again means it leaked: the whole family dies, including r2's successor
	r3 := decode(t, refresh(r2))["refresh_token"].(string)
	if rec := refresh(r1); rec.Code != 400 {
		t.Fatalf("reused token must fail: %d", rec.Code)
	}
	if rec := refresh(r3); rec.Code != 400 {
		t.Fatalf("family must be revoked after reuse: %d", rec.Code)
	}
}

func TestRefreshCannotWidenScope(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	tok := decode(t, f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {f.getCode(t, "orders:read")},
		"redirect_uri": {"https://app.test/cb"}, "code_verifier": {verifier}, "client_id": {"spa"}}, nil))
	rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}, "client_id": {"spa"}, "scope": {"orders:read admin"}}, nil)
	if rec.Code != 400 || decode(t, rec)["error"] != "invalid_scope" {
		t.Fatalf("widening: %d %s", rec.Code, rec.Body)
	}
}

func TestConsentHookAndConfig(t *testing.T) {
	f := newFixture(t, func(c *Config) {
		c.Consent = func(w http.ResponseWriter, r *http.Request, id graft.Identity, cl Client, scopes []string) (bool, bool) {
			return r.Header.Get("X-Consent") == "yes", true
		}
	})
	defer f.web.Close()
	rec := f.do("GET", f.authorizeURL("thirdparty", "https://tp.test/cb", "orders:read"), nil, map[string]string{"X-User": "ann", "X-Consent": "yes"})
	if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("code") == "" {
		t.Fatalf("approved consent: %s", rec.Header().Get("Location"))
	}
	rec = f.do("GET", f.authorizeURL("thirdparty", "https://tp.test/cb", "orders:read"), nil, map[string]string{"X-User": "ann"})
	if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("error") != "access_denied" {
		t.Fatalf("denied consent: %s", rec.Header().Get("Location"))
	}
	disc := decode(t, f.do("GET", "/.well-known/openid-configuration", nil, nil))
	if disc["issuer"] != "http://auth.test" || disc["token_endpoint"] != "http://auth.test/oauth/token" {
		t.Fatalf("discovery: %v", disc)
	}
	if _, err := New(Config{Issuer: "http://x"}); err == nil {
		t.Fatal("http issuer must be refused")
	}
	k, _ := GenerateKey()
	if _, err := New(Config{Issuer: "https://x", Keys: []SigningKey{k}}); err == nil {
		t.Fatal("missing clients/authenticate must be refused")
	}
	_ = time.Second
}

func b64std(s string) string { return base64Std(s) }

// Another client presenting a stolen refresh token is refused, and the token
// is neither used up nor taken for reuse: its rightful client keeps working.
func TestARefreshTokenOfAnotherClientIsLeftAlone(t *testing.T) {
	f := newFixture(t, nil)
	defer f.web.Close()
	tok := decode(t, f.do("POST", "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {f.getCode(t, "orders:read")},
		"redirect_uri": {"https://app.test/cb"}, "code_verifier": {verifier}, "client_id": {"spa"}}, nil))
	rt := tok["refresh_token"].(string)
	if rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"otherapp"}}, nil); rec.Code != 400 {
		t.Fatalf("another client's token must be refused: %d", rec.Code)
	}
	if rec := f.do("POST", "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"spa"}}, nil); rec.Code != 200 {
		t.Fatalf("the rightful client's token must still work: %d %s", rec.Code, rec.Body)
	}
}
