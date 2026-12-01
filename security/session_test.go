package security

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

type loginRes struct {
	CSRF string `json:"csrf"`
}

type sessEnv struct {
	*harness
	sess  *Sessions
	store *MemorySessionStore
}

func startSessions(t *testing.T, session map[string]any) *sessEnv {
	t.Helper()
	logs := &capture{}
	store := NewMemorySessionStore()
	sec := map[string]any{"session": map[string]any{"enabled": true}}
	for k, v := range session {
		sec["session"].(map[string]any)[k] = v
	}
	cfg := map[string]any{"server": map[string]any{"port": 0}, "security": sec}
	env := &sessEnv{store: store}
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(logs, nil))), graft.WithConfig(config.FromMap(cfg)),
		web.Module(), Module(WithSessionStore(store), WithAuthenticators(AuthenticatorFunc(func(r *http.Request) (graft.Identity, bool, error) {
			if r.Header.Get("X-Test-Bearer") == "ada" {
				return graft.Identity{Subject: "ada-api"}, true, nil
			}
			return graft.Identity{}, false, nil
		}))),
		graft.NewModule("api", graft.Invoke(func(r *web.Router, s *Security) {
			env.sess = s.Sessions()
			web.Post(r, "/login", web.Endpoint[web.Empty, web.Decorated[loginRes]]{Name: "login", Public: true,
				Run: func(ctx context.Context, _ web.Empty) (web.Decorated[loginRes], error) {
					c, csrf, err := env.sess.Start(ctx, graft.Identity{Subject: "ada", Roles: []string{"dev"}})
					if err != nil {
						return web.Decorated[loginRes]{}, err
					}
					return web.WithCookie(loginRes{csrf}, c), nil
				}})
			web.Get(r, "/me", web.Endpoint[web.Empty, whoRes]{Name: "me", Auth: web.Authenticated(),
				Run: func(ctx context.Context, _ web.Empty) (whoRes, error) {
					id, _ := graft.IdentityFrom(ctx)
					return whoRes{id.Subject, id.Roles}, nil
				}})
			web.Get(r, "/open", web.Endpoint[web.Empty, whoRes]{Name: "open", Public: true,
				Run: func(ctx context.Context, _ web.Empty) (whoRes, error) {
					id, _ := graft.IdentityFrom(ctx)
					return whoRes{Subject: id.Subject}, nil
				}})
			web.Post(r, "/transfer", web.Endpoint[web.Empty, web.Empty]{Name: "transfer", Auth: web.Authenticated(),
				Run: func(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil }})
			web.Get(r, "/csrf", web.Endpoint[web.Empty, loginRes]{Name: "csrf", Auth: web.Authenticated(),
				Run: func(ctx context.Context, _ web.Empty) (loginRes, error) {
					tok, err := env.sess.CSRFToken(ctx)
					return loginRes{tok}, err
				}})
			web.Post(r, "/logout", web.Endpoint[web.Empty, web.Decorated[web.Empty]]{Name: "logout", Auth: web.Authenticated(),
				Run: func(ctx context.Context, _ web.Empty) (web.Decorated[web.Empty], error) {
					c, err := env.sess.End(ctx)
					return web.WithCookie(web.Empty{}, c), err
				}})
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	var srv *web.Server
	_ = app.Container().Invoke(func(s *web.Server) { srv = s })
	env.harness = &harness{base: "http://" + srv.Addr(), logs: logs, app: app}
	return env
}

// login returns the cookie header value and the CSRF token.
func (e *sessEnv) login(t *testing.T) (cookie, csrf string, hdr http.Header) {
	t.Helper()
	code, body, h := e.do(t, "POST", "/login")
	if code != 200 {
		t.Fatalf("login: %d %s", code, body)
	}
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == "__Host-graft_session" {
			cookie = c.Name + "=" + c.Value
		}
	}
	var env web.Envelope[loginRes]
	_ = json.Unmarshal([]byte(body), &env)
	csrf = env.Data.CSRF
	if cookie == "" || csrf == "" {
		t.Fatalf("no cookie or token: %v %s", h, body)
	}
	return cookie, csrf, h
}

func TestSessionCookieAttributes(t *testing.T) {
	e := startSessions(t, nil)
	_, _, h := e.login(t)
	sc := h.Get("Set-Cookie")
	for _, want := range []string{"__Host-graft_session=", "HttpOnly", "Secure", "SameSite=Lax", "Path=/", "Max-Age=43200"} {
		if !strings.Contains(sc, want) {
			t.Errorf("cookie lacks %q: %s", want, sc)
		}
	}
	if strings.Contains(sc, "Domain") {
		t.Error("a __Host- cookie must not set Domain")
	}
}

func TestSessionAuthenticatesAndStoreHoldsOnlyADigest(t *testing.T) {
	e := startSessions(t, nil)
	if code, _, _ := e.do(t, "GET", "/me"); code != 401 {
		t.Fatalf("no session: %d", code)
	}
	cookie, _, _ := e.login(t)
	code, body, _ := e.do(t, "GET", "/me", "Cookie", cookie)
	if code != 200 || !strings.Contains(body, `"ada"`) {
		t.Fatalf("%d %s", code, body)
	}
	value := strings.SplitN(cookie, "=", 2)[1]
	e.store.mu.Lock()
	for k := range e.store.m {
		if strings.Contains(k, value) || len(k) != 64 {
			t.Errorf("the store key must be a SHA-256 digest, not the cookie value: %q", k)
		}
	}
	e.store.mu.Unlock()
	if strings.Contains(e.logs.String(), value) {
		t.Fatal("the session id must never be logged")
	}
}

func TestCSRFIsRequiredOnUnsafeMethodsOnly(t *testing.T) {
	e := startSessions(t, nil)
	cookie, csrf, _ := e.login(t)
	if code, _, _ := e.do(t, "GET", "/me", "Cookie", cookie); code != 200 {
		t.Fatalf("GET needs no token: %d", code)
	}
	code, body, _ := e.do(t, "POST", "/transfer", "Cookie", cookie)
	if code != 403 || !strings.Contains(body, "CSRF_FAILED") {
		t.Fatalf("missing token: %d %s", code, body)
	}
	if code, _, _ := e.do(t, "POST", "/transfer", "Cookie", cookie, "X-CSRF-Token", "wrong"); code != 403 {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _, _ := e.do(t, "POST", "/transfer", "Cookie", cookie, "X-CSRF-Token", csrf); code != 200 {
		t.Fatalf("right token: %d", code)
	}
	if !strings.Contains(e.logs.String(), "event=csrf_rejected") {
		t.Fatal("a rejected request must be audited")
	}
	// the response does not reveal why
	if strings.Contains(body, "mismatch") || strings.Contains(body, "missing") {
		t.Fatalf("the reason stays in the log: %s", body)
	}
}

func TestCSRFChecksOrigin(t *testing.T) {
	e := startSessions(t, map[string]any{"trusted_origins": []string{"https://app.example.com"}})
	cookie, csrf, _ := e.login(t)
	host := strings.TrimPrefix(e.base, "http://")
	post := func(origin string, extra ...string) int {
		h := append([]string{"Cookie", cookie, "X-CSRF-Token", csrf}, extra...)
		if origin != "" {
			h = append(h, "Origin", origin)
		}
		code, _, _ := e.do(t, "POST", "/transfer", h...)
		return code
	}
	if c := post("http://evil.example"); c != 403 {
		t.Fatalf("a foreign origin with a valid token is still rejected: %d", c)
	}
	if c := post("null"); c != 403 {
		t.Fatalf("an opaque origin: %d", c)
	}
	if c := post("http://" + host); c != 200 {
		t.Fatalf("same origin: %d", c)
	}
	if c := post("https://app.example.com"); c != 200 {
		t.Fatalf("a trusted origin: %d", c)
	}
	if c := post(""); c != 200 {
		t.Fatalf("no Origin (a non-browser client with the token): %d", c)
	}
	if c := post("", "Referer", "http://evil.example/page"); c != 403 {
		t.Fatalf("Referer is consulted when Origin is absent: %d", c)
	}
}

func TestOtherCredentialsAreNotSubjectToCSRF(t *testing.T) {
	e := startSessions(t, nil)
	if code, _, _ := e.do(t, "POST", "/transfer", "X-Test-Bearer", "ada"); code != 200 {
		t.Fatalf("a non-cookie credential is not ambient: %d", code)
	}
}

func TestCSRFCanBeSwitchedOff(t *testing.T) {
	e := startSessions(t, map[string]any{"csrf": false})
	cookie, _, _ := e.login(t)
	if code, _, _ := e.do(t, "POST", "/transfer", "Cookie", cookie); code != 200 {
		t.Fatalf("%d", code)
	}
}

func TestCSRFTokenCanBeReissued(t *testing.T) {
	e := startSessions(t, nil)
	cookie, csrf, _ := e.login(t)
	code, body, _ := e.do(t, "GET", "/csrf", "Cookie", cookie)
	if code != 200 || !strings.Contains(body, csrf) {
		t.Fatalf("%d %s", code, body)
	}
}

func TestLogoutEndsTheSession(t *testing.T) {
	e := startSessions(t, nil)
	cookie, csrf, _ := e.login(t)
	code, _, h := e.do(t, "POST", "/logout", "Cookie", cookie, "X-CSRF-Token", csrf)
	if code != 200 || !strings.Contains(h.Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("%d %v", code, h)
	}
	if code, _, _ := e.do(t, "GET", "/me", "Cookie", cookie); code != 401 {
		t.Fatalf("the old cookie must be dead server-side, not just forgotten: %d", code)
	}
	if e.store.Len() != 0 {
		t.Fatal("the session must be deleted from the store")
	}
}

func TestLoginWhileLoggedInReplacesTheSession(t *testing.T) {
	e := startSessions(t, nil)
	old, csrf, _ := e.login(t)
	// Even the login endpoint is protected against cross-site requests once a
	// session cookie is present (login CSRF), so the token is required.
	if code, _, _ := e.do(t, "POST", "/login", "Cookie", old); code != 403 {
		t.Fatalf("login CSRF: %d", code)
	}
	code, _, h := e.do(t, "POST", "/login", "Cookie", old, "X-CSRF-Token", csrf)
	if code != 200 || h.Get("Set-Cookie") == "" {
		t.Fatalf("%d %v", code, h)
	}
	if code, _, _ := e.do(t, "GET", "/me", "Cookie", old); code != 401 {
		t.Fatalf("the previous session identifier must be retired at login (fixation): %d", code)
	}
	if e.store.Len() != 1 {
		t.Fatalf("one live session expected, have %d", e.store.Len())
	}
}

func TestStaleOrForgedCookiesAreAnonymousNotErrors(t *testing.T) {
	e := startSessions(t, nil)
	for _, c := range []string{
		"__Host-graft_session=" + strings.Repeat("A", 43), // well formed, unknown
		"__Host-graft_session=short",
		"__Host-graft_session=" + strings.Repeat("A", 42) + "/",
	} {
		if code, body, _ := e.do(t, "GET", "/open", "Cookie", c); code != 200 || !strings.Contains(body, `"subject":""`) {
			t.Fatalf("a public page must load for a stale cookie: %d %s", code, body)
		}
		if code, _, _ := e.do(t, "GET", "/me", "Cookie", c); code != 401 {
			t.Fatalf("and a protected one answers 401: %d", code)
		}
	}
}

func TestSessionTimeouts(t *testing.T) {
	e := startSessions(t, map[string]any{"idle_timeout": "10m", "absolute_timeout": "1h"})
	clock := time.Now()
	e.sess.now = func() time.Time { return clock }
	e.store.now = func() time.Time { return clock }
	cookie, _, _ := e.login(t)

	clock = clock.Add(9 * time.Minute)
	if code, _, _ := e.do(t, "GET", "/me", "Cookie", cookie); code != 200 {
		t.Fatalf("within the idle window: %d", code)
	}
	// activity extends the idle window
	for range 5 {
		clock = clock.Add(9 * time.Minute)
		if code, _, _ := e.do(t, "GET", "/me", "Cookie", cookie); code != 200 {
			t.Fatalf("an active session stays alive: %d", code)
		}
	}
	// ~54 minutes in: the absolute limit (1h) ends it however active
	clock = clock.Add(9 * time.Minute)
	if code, _, _ := e.do(t, "GET", "/me", "Cookie", cookie); code != 401 {
		t.Fatalf("absolute timeout: %d", code)
	}
	cookie2, _, _ := e.login(t)
	clock = clock.Add(11 * time.Minute)
	if code, _, _ := e.do(t, "GET", "/me", "Cookie", cookie2); code != 401 {
		t.Fatalf("idle timeout: %d", code)
	}
}

func TestSessionConfigValidation(t *testing.T) {
	good := SessionConfig{Enabled: true, CookieName: "sid", Secure: true, SameSite: "lax", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, CSRF: true}
	cases := map[string]func(*SessionConfig){
		"__Host- without Secure": func(c *SessionConfig) { c.CookieName = "__Host-x"; c.Secure = false },
		"none without Secure":    func(c *SessionConfig) { c.SameSite = "none"; c.Secure = false },
		"bad same_site":          func(c *SessionConfig) { c.SameSite = "sideways" },
		"bad origin":             func(c *SessionConfig) { c.TrustedOrigins = []string{"app.example.com"} },
		"zero timeout":           func(c *SessionConfig) { c.IdleTimeout = 0 },
	}
	if _, err := NewSessions(good, nil, nil); err != nil {
		t.Fatal(err)
	}
	for name, mod := range cases {
		c := good
		mod(&c)
		if _, err := NewSessions(c, nil, nil); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestStartRefusesAnIdentityWithoutASubject(t *testing.T) {
	s, _ := NewSessions(SessionConfig{CookieName: "sid", Secure: true, IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour}, nil, nil)
	if _, _, err := s.Start(context.Background(), graft.Identity{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestMemoryStoreExpiresAndSweeps(t *testing.T) {
	s := NewMemorySessionStore()
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	for i := range 1500 {
		_ = s.Save(ctx, string(rune('a'+i%26))+time.Duration(i).String(), SessionData{Subject: "x"}, time.Minute)
	}
	now = now.Add(2 * time.Minute)
	for i := range 1100 { // crosses a sweep boundary with everything expired
		_ = s.Save(ctx, "fresh"+time.Duration(i).String(), SessionData{Subject: "y"}, time.Hour)
	}
	if n := s.Len(); n > 1200 {
		t.Fatalf("expired entries must be swept: %d held", n)
	}
	if _, ok, _ := s.Load(ctx, "fresh0s"); !ok {
		t.Fatal("live entry lost")
	}
}

// A request that loaded the session before logout must not bring it back when it
// records its activity afterwards.
func TestTouchNeverResurrectsADeletedSession(t *testing.T) {
	st := NewMemorySessionStore()
	ctx := context.Background()
	_ = st.Save(ctx, "k", SessionData{Subject: "ada"}, time.Hour)
	_ = st.Delete(ctx, "k")
	_ = st.Touch(ctx, "k", time.Now(), time.Hour)
	if _, ok, _ := st.Load(ctx, "k"); ok || st.Len() != 0 {
		t.Fatal("Touch must not create a session")
	}
	_ = st.Save(ctx, "k", SessionData{Subject: "ada"}, time.Minute)
	_ = st.Touch(ctx, "k", time.Now(), time.Hour)
	if d, ok, _ := st.Load(ctx, "k"); !ok || d.Subject != "ada" {
		t.Fatal("Touch keeps a live session and extends it")
	}
}
