package integration

// The OAuth 2.0 / OpenID Connect login (security/oauth2) against Keycloak:
// authorization code with PKCE, which the realm's client requires, driven the
// way a browser drives it: follow the redirect, fill in Keycloak's login form,
// follow the redirect back.

import (
	"crypto/rand"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/security/oauth2"
	"github.com/Octophyn/graft/web"
)

var formAction = regexp.MustCompile(`<form[^>]+id="kc-form-login"[^>]+action="([^"]+)"`)

type loginApp struct {
	srv  *httptest.Server
	sess *security.Sessions
}

// startLoginApp serves the login flow on a real port (Keycloak redirects the
// browser back to it) and a /me page that shows who the session belongs to.
func startLoginApp(t *testing.T) *loginApp {
	t.Helper()
	issuer := need(t, "GRAFT_IT_KEYCLOAK_ISSUER")
	sess, err := security.NewSessions(security.SessionConfig{Enabled: true, CookieName: "sid", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	app := &loginApp{sess: sess}
	mux := http.NewServeMux()
	app.srv = httptest.NewServer(mux)
	t.Cleanup(app.srv.Close)

	prov := oauth2.OIDC("keycloak", issuer, "graft-web", "graft-web-secret", "openid")
	prov.AllowInsecure = true // Keycloak serves plain HTTP in the test setup
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	login, err := oauth2.NewLogin(oauth2.LoginConfig{Providers: []*oauth2.Provider{prov}, BaseURL: app.srv.URL, Insecure: true,
		StateKey: key, Establisher: security.SessionEstablisher(sess), Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	r := web.NewRouter()
	if err := login.Mount(r); err != nil {
		t.Fatal(err)
	}
	mux.Handle("/oauth2/", r)
	mux.HandleFunc("/me", func(w http.ResponseWriter, req *http.Request) {
		id, ok, err := sess.Authenticator().Authenticate(req)
		if err != nil || !ok {
			http.Error(w, "anonymous", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, id.Subject+"|"+claim(id.Claims, "email")+"|"+claim(id.Claims, "name"))
	})
	return app
}

func claim(c map[string]any, k string) string { s, _ := c[k].(string); return s }

func browser(t *testing.T) *http.Client {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 20 * time.Second}
}

// startLogin follows the redirect to Keycloak and returns its login form's
// target.
func startLogin(t *testing.T, b *http.Client, app *loginApp) string {
	t.Helper()
	resp, err := b.Get(app.srv.URL + "/oauth2/login/keycloak?return_to=/me")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := formAction.FindSubmatch(page)
	if resp.StatusCode != 200 || m == nil {
		t.Fatalf("expected Keycloak's login page, got %d at %s:\n%.400s", resp.StatusCode, resp.Request.URL, page)
	}
	if q := resp.Request.URL.Query(); q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" {
		t.Fatalf("the authorization request lacks PKCE or a nonce: %s", resp.Request.URL)
	}
	return html.UnescapeString(string(m[1]))
}

func TestOAuth2LoginWithKeycloak(t *testing.T) {
	app := startLoginApp(t)
	b := browser(t)
	action := startLogin(t, b, app)
	resp, err := b.PostForm(action, url.Values{"username": {"alice"}, "password": {"alice-password"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Request.URL.Path != "/me" {
		t.Fatalf("after the login the browser lands on /me: %d at %s: %.300s", resp.StatusCode, resp.Request.URL, body)
	}
	parts := strings.Split(string(body), "|")
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "keycloak:") || parts[1] != "alice@example.com" || parts[2] != "Alice Liddell" {
		t.Fatalf("the session holds Keycloak's user: %q", body)
	}

	// The callback cannot be replayed: the state cookie is spent.
	replay := browser(t)
	r2, err := replay.Get(app.srv.URL + "/oauth2/callback/keycloak?code=reused&state=forged")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode < 400 {
		t.Fatalf("a callback without this browser's state must be refused: %d", r2.StatusCode)
	}
}

func TestOAuth2LoginWrongPasswordStaysAtKeycloak(t *testing.T) {
	app := startLoginApp(t)
	b := browser(t)
	action := startLogin(t, b, app)
	resp, err := b.PostForm(action, url.Values{"username": {"alice"}, "password": {"wrong"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if strings.HasPrefix(resp.Request.URL.String(), app.srv.URL) {
		t.Fatalf("a wrong password must not come back to the application: %s", resp.Request.URL)
	}
	me, err := b.Get(app.srv.URL + "/me")
	if err != nil {
		t.Fatal(err)
	}
	me.Body.Close()
	if me.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no session after a failed login: %d", me.StatusCode)
	}
}
