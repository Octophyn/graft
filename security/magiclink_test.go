package security

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

type linkEnv struct {
	flow *magicLink
	r    *web.Router
	sent []string
	sess *Sessions
}

func newLinkEnv(t *testing.T, mut func(*MagicLinkConfig)) *linkEnv {
	t.Helper()
	e := &linkEnv{}
	e.sess, _ = NewSessions(SessionConfig{Enabled: true, CookieName: "sid", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour}, nil, nil)
	cfg := MagicLinkConfig{BaseURL: "https://app.test", Establisher: SessionEstablisher(e.sess), Logger: slog.New(slog.DiscardHandler),
		Sender: LinkSenderFunc(func(_ context.Context, addr, link string, _ time.Time) error {
			e.sent = append(e.sent, addr+" "+link)
			return nil
		})}
	if mut != nil {
		mut(&cfg)
	}
	f, err := NewMagicLink(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.flow = f.(*magicLink)
	e.r = web.NewRouter()
	f.Mount(e.r)
	return e
}

func (e *linkEnv) post(path, ctype, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", ctype)
	rec := httptest.NewRecorder()
	e.r.ServeHTTP(rec, req)
	e.flow.pending.Wait() // the link is sent after the response
	return rec
}

func (e *linkEnv) token(t *testing.T, i int) string {
	t.Helper()
	if len(e.sent) <= i {
		t.Fatalf("no link sent (%d)", len(e.sent))
	}
	u, _ := url.Parse(strings.Fields(e.sent[i])[1])
	return u.Query().Get("token")
}

func TestMagicLinkLogin(t *testing.T) {
	e := newLinkEnv(t, nil)
	rec := e.post("/magic/request", "application/json", `{"email":"Ann@Example.com"}`)
	if rec.Code != 202 || len(e.sent) != 1 || !strings.HasPrefix(e.sent[0], "ann@example.com https://app.test/magic/verify?token=") {
		t.Fatalf("request: %d sent=%v", rec.Code, e.sent)
	}
	tok := e.token(t, 0)
	// GET (what a mail scanner does) must not spend the link
	g := httptest.NewRecorder()
	e.r.ServeHTTP(g, httptest.NewRequest("GET", "/magic/verify?token="+url.QueryEscape(tok), nil))
	if g.Code != 200 || !strings.Contains(g.Body.String(), tok) {
		t.Fatalf("confirmation page: %d", g.Code)
	}
	rec = e.post("/magic/verify", "application/x-www-form-urlencoded", "token="+url.QueryEscape(tok))
	if rec.Code != 200 || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(rec.Result().Cookies()[0])
	id, ok, _ := e.sess.Authenticator().Authenticate(r)
	if !ok || id.Subject != "magic-link:ann@example.com" || id.Claims["email_verified"] != true {
		t.Fatalf("identity %+v", id)
	}
	if again := e.post("/magic/verify", "application/json", `{"token":"`+tok+`"}`); again.Code != 401 {
		t.Fatalf("a link must work once, got %d", again.Code)
	}
}

func TestMagicLinkAbuse(t *testing.T) {
	e := newLinkEnv(t, func(c *MagicLinkConfig) {
		c.Allow = func(_ context.Context, a string) bool { return strings.HasSuffix(a, "@corp.test") }
	})
	allowed := e.post("/magic/request", "application/json", `{"email":"a@corp.test"}`)
	denied := e.post("/magic/request", "application/json", `{"email":"x@evil.test"}`)
	again := e.post("/magic/request", "application/json", `{"email":"a@corp.test"}`)
	if allowed.Body.String() != denied.Body.String() || allowed.Code != denied.Code || again.Code != allowed.Code || allowed.Body.String() != again.Body.String() {
		t.Fatal("responses must not reveal allowed, denied or throttled addresses")
	}
	if len(e.sent) != 1 {
		t.Fatalf("expected exactly one link (deny + cooldown), got %d", len(e.sent))
	}
	if rec := e.post("/magic/request", "application/json", `{"email":"not an address"}`); rec.Code != 400 {
		t.Fatalf("bad address: %d", rec.Code)
	}
	if rec := e.post("/magic/verify", "application/json", `{"token":"forged"}`); rec.Code != 401 {
		t.Fatalf("forged token: %d", rec.Code)
	}
	// a refused mapper never logs in, and burns the link
	e2 := newLinkEnv(t, func(c *MagicLinkConfig) {
		c.Mapper = func(context.Context, Principal) (graft.Identity, error) { return graft.Identity{}, http.ErrNoCookie }
	})
	e2.post("/magic/request", "application/json", `{"email":"a@b.co"}`)
	if rec := e2.post("/magic/verify", "application/json", `{"token":"`+e2.token(t, 0)+`"}`); rec.Code != 403 || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("refused: %d", rec.Code)
	}
	if _, err := NewMagicLink(MagicLinkConfig{BaseURL: "http://x", Sender: LinkSenderFunc(nil), Establisher: EstablisherFunc(nil)}); err == nil {
		t.Fatal("http base url must be refused")
	}
}

// The answer must not wait for anything that depends on the address: a slow
// Allow lookup (or mail server) would otherwise tell known accounts apart.
func TestMagicLinkAnswersBeforeCheckingTheAddress(t *testing.T) {
	release := make(chan struct{})
	e := newLinkEnv(t, func(c *MagicLinkConfig) {
		c.Allow = func(context.Context, string) bool { <-release; return true }
	})
	req := httptest.NewRequest("POST", "/magic/request", strings.NewReader(`{"email":"ann@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { e.r.ServeHTTP(rec, req); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the response waited for the Allow check")
	}
	if rec.Code != 202 {
		t.Fatalf("%d", rec.Code)
	}
	close(release)
	e.flow.pending.Wait()
	if len(e.sent) != 1 {
		t.Fatalf("the link is still sent afterwards: %v", e.sent)
	}
}

func TestMagicLinkVerifyRefusesForeignOrigins(t *testing.T) {
	e := newLinkEnv(t, func(c *MagicLinkConfig) { c.TrustedOrigins = []string{"https://front.test"} })
	e.post("/magic/request", "application/json", `{"email":"ann@example.com"}`)
	tok := e.token(t, 0)
	verify := func(origin string) int {
		req := httptest.NewRequest("POST", "https://app.test/magic/verify", strings.NewReader("token="+url.QueryEscape(tok)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		e.r.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, o := range []string{"https://evil.test", "null", "https://app.test.evil.test"} {
		if code := verify(o); code != 403 {
			t.Errorf("origin %s: %d, want 403 (login CSRF)", o, code)
		}
	}
	if code := verify("https://front.test"); code != 200 {
		t.Fatalf("a trusted origin may verify: %d", code)
	}
}

// Signing in again from a browser that still holds a session ends that session:
// the flow runs unguarded, so the establisher reads the cookie itself.
func TestFlowLoginEndsThePreviousSession(t *testing.T) {
	e := newLinkEnv(t, func(c *MagicLinkConfig) { c.Cooldown = time.Nanosecond })
	login := func(old *http.Cookie) *http.Cookie {
		e.post("/magic/request", "application/json", `{"email":"ann@example.com"}`)
		tok := e.token(t, len(e.sent)-1)
		req := httptest.NewRequest("POST", "/magic/verify", strings.NewReader("token="+url.QueryEscape(tok)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if old != nil {
			req.AddCookie(old)
		}
		rec := httptest.NewRecorder()
		e.r.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("verify: %d %s", rec.Code, rec.Body)
		}
		return rec.Result().Cookies()[0]
	}
	authed := func(c *http.Cookie) bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(c)
		_, ok, _ := e.sess.Authenticator().Authenticate(r)
		return ok
	}
	first := login(nil)
	time.Sleep(time.Millisecond) // past the cooldown
	second := login(first)
	if authed(first) || !authed(second) {
		t.Fatalf("first session alive=%v, second alive=%v", authed(first), authed(second))
	}
}
