package security

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

// startLockout boots an app with a small lockout configuration and an audit
// sink that records every event.
func startLockout(t *testing.T, routes func(*web.Router), opts ...ModuleOption) (*harness, *Security, *recordingSink) {
	t.Helper()
	logs := &capture{}
	cfg := map[string]any{
		"server": map[string]any{"port": 0},
		"security": map[string]any{
			"jwt":     map[string]any{"secret": secret32},
			"lockout": map[string]any{"max_failures": 3, "ip_max_failures": 4, "window": "1m", "duration": "1m", "max_duration": "10m"},
		},
	}
	sink := &recordingSink{}
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(logs, nil))), graft.WithConfig(config.FromMap(cfg)),
		web.Module(), Module(append(opts, WithAuditSink(sink))...), graft.NewModule("api", graft.Invoke(routes)))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	var srv *web.Server
	var sec *Security
	_ = app.Container().Invoke(func(s *web.Server, x *Security) { srv, sec = s, x })
	return &harness{base: "http://" + srv.Addr(), logs: logs, app: app}, sec, sink
}

type recordingSink struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (s *recordingSink) Audit(_ context.Context, e AuditEvent) {
	s.mu.Lock()
	s.events = append(s.events, e)
	s.mu.Unlock()
}

func (s *recordingSink) types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.events))
	for i, e := range s.events {
		out[i] = e.Type
	}
	return out
}

func (s *recordingSink) find(typ string) (AuditEvent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.Type == typ {
			return e, true
		}
	}
	return AuditEvent{}, false
}

// Guessing API keys from one IP locks that IP out: past the limit even the
// right key is refused (429 LOCKED_OUT with Retry-After), while public
// endpoints keep working.
func TestGuessedAPIKeysLockTheIPOut(t *testing.T) {
	h, _, sink := startLockout(t, func(r *web.Router) {
		route(r, "/private", web.Authenticated())
		routePublic(r, "/public")
	}, apiKeySource())
	for i := range 3 {
		if code, _, _ := h.do(t, "GET", "/private", "X-API-Key", "wrong-key-"+string(rune('a'+i))); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	code, body, hdr := h.do(t, "GET", "/private", "X-API-Key", "wrong-key-d") // the fourth failure locks
	if code != http.StatusTooManyRequests || !strings.Contains(body, "LOCKED_OUT") || hdr.Get("Retry-After") == "" {
		t.Fatalf("locked: %d %s", code, body)
	}
	if code, body, _ := h.do(t, "GET", "/private", "X-API-Key", apiKey); code != http.StatusTooManyRequests {
		t.Fatalf("the right key from a locked IP is refused too: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "GET", "/public"); code != http.StatusOK {
		t.Fatalf("public endpoints still work: %d", code)
	}
	e, ok := sink.find(AuditLockedOut)
	if !ok || e.Details["key"] != "ip" || e.RemoteIP == "" {
		t.Fatalf("the lockout is audited: %+v %v", e, sink.types())
	}
	if e, ok := sink.find(AuditAuthenticationFailed); !ok || e.Endpoint == "" || e.Reason == "" || e.Method != "GET" || e.Path != "/private" {
		t.Fatalf("failures are audited with the request's facts: %+v", e)
	}
}

// Expired or forged tokens are not guesses: many of them never lock anyone out.
func TestTokenFailuresDoNotLockOut(t *testing.T) {
	h, _, _ := startLockout(t, func(r *web.Router) { route(r, "/private", web.Authenticated()) }, apiKeySource())
	for range 10 {
		if code, _, _ := h.do(t, "GET", "/private", "Authorization", "Bearer not.a.valid.token"); code != http.StatusUnauthorized {
			t.Fatalf("a bad token is a 401, never a lockout: %d", code)
		}
	}
	if code, _, _ := h.do(t, "GET", "/private", "X-API-Key", apiKey); code != http.StatusOK {
		t.Fatalf("the IP was not locked: %d", code)
	}
}

func lockReq(ip string) *http.Request {
	r := httptest.NewRequest("POST", "/login", nil)
	r.RemoteAddr = ip + ":1234"
	return r
}

// The application's own login: per account and per IP, doubling locks,
// success resets the account but not the IP.
func TestLockoutForTheApplicationsLogin(t *testing.T) {
	sink := &recordingSink{}
	a := &auditor{log: slog.New(slog.DiscardHandler), sinks: []AuditSink{sink}}
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	l := newLockout(LockoutConfig{Enabled: true, MaxFailures: 3, IPMaxFailures: 100, Window: time.Minute, Duration: time.Minute, MaxDuration: 3 * time.Minute}, nil, a)
	l.now = func() time.Time { return now }

	alice := func() *http.Request { return lockReq("10.0.0.1") }
	for range 2 {
		l.Failed(alice(), "alice@example.com")
	}
	if err := l.Check(alice(), "alice@example.com"); err != nil {
		t.Fatal("under the limit")
	}
	l.Succeeded(alice(), "alice@example.com")
	l.Failed(alice(), "alice@example.com")
	l.Failed(alice(), "alice@example.com")
	if err := l.Check(alice(), "alice@example.com"); err != nil {
		t.Fatal("a success resets the account's count")
	}
	l.Failed(alice(), "alice@example.com") // third since the success: locked
	err := l.Check(lockReq("10.9.9.9"), "alice@example.com")
	if err == nil {
		t.Fatal("the account is locked from any IP")
	}
	if err := l.Check(alice(), "bob@example.com"); err != nil {
		t.Fatal("another account from the same IP is not")
	}
	// The first lock is one minute; the next one two, then capped at three.
	now = now.Add(61 * time.Second)
	if err := l.Check(alice(), "alice@example.com"); err != nil {
		t.Fatal("expired")
	}
	for range 3 {
		l.Failed(alice(), "alice@example.com")
	}
	now = now.Add(61 * time.Second)
	if err := l.Check(alice(), "alice@example.com"); err == nil {
		t.Fatal("the second lock lasts longer")
	}
	types := strings.Join(func() []string { s := sink.types(); return s }(), ",")
	for _, want := range []string{AuditLoginFailed, AuditLoginSucceeded, AuditLockedOut, AuditLockedOutRequestRefused} {
		if !strings.Contains(types, want) {
			t.Errorf("event %s not audited: %s", want, types)
		}
	}
	if ev, _ := sink.find(AuditLoginFailed); ev.Subject != "alice@example.com" {
		t.Fatalf("the account is the subject: %+v", ev)
	}
}

// Two instances sharing a store see the same lock.
func TestLockoutSharedStore(t *testing.T) {
	store := newMemLockStore()
	a := &auditor{log: slog.New(slog.DiscardHandler)}
	cfg := LockoutConfig{Enabled: true, MaxFailures: 2, IPMaxFailures: 100, Window: time.Minute, Duration: time.Minute, MaxDuration: time.Hour}
	one, two := newLockout(cfg, store, a), newLockout(cfg, store, a)
	one.Failed(lockReq("10.0.0.1"), "carol")
	two.Failed(lockReq("10.0.0.2"), "carol")
	if one.Check(lockReq("10.0.0.3"), "carol") == nil {
		t.Fatal("failures on two instances add up")
	}
	for k := range store.m {
		if strings.Contains(k, "carol") || strings.Contains(k, "10.0.0") {
			t.Fatalf("keys are hashed: %s", k)
		}
	}
	off := newLockout(LockoutConfig{}, nil, a)
	off.Failed(lockReq("1.1.1.1"), "x")
	if off.Check(lockReq("1.1.1.1"), "x") != nil {
		t.Fatal("disabled")
	}
}

func TestApplicationAuditEvents(t *testing.T) {
	h, sec, sink := startLockout(t, func(r *web.Router) { routePublic(r, "/public") })
	_ = h
	req := httptest.NewRequest("POST", "/admin/users/7/roles", nil)
	req = req.WithContext(graft.WithTenant(graft.WithIdentity(graft.WithRequestID(req.Context(), "req-9"), graft.Identity{Subject: "admin-1", Source: "jwt"}), "acme"))
	sec.Audit(req.Context(), req, AuditEvent{Type: AuditRoleChanged, Details: map[string]string{"target": "7", "roles": "admin"}})
	e, ok := sink.find(AuditRoleChanged)
	if !ok || e.Subject != "admin-1" || e.Tenant != "acme" || e.RequestID != "req-9" || e.Details["target"] != "7" || e.Time.IsZero() || e.RemoteIP == "" {
		t.Fatalf("filled from the request: %+v", e)
	}
	sec.Audit(context.Background(), nil, AuditEvent{Type: AuditLogout, Subject: "u1"})
	if _, ok := sink.find(AuditLogout); !ok {
		t.Fatal("without a request")
	}
}
