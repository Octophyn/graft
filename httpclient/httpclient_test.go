package httpclient

import (
	"context"
	"errors"
	"github.com/Octophyn/graft/resilience"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/tracetest"
)

var (
	ctx   = context.Background()
	quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
)

func baseCfg() Config {
	return Config{Timeout: 5 * time.Second, Retries: 2, BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond,
		RetryBudget: 1, BreakerFailures: 5, BreakerCooldown: time.Second, MaxResponseBytes: 1 << 20}
}

// sleeps records the delays a client would have waited, without waiting.
type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) fn(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.d = append(s.d, d)
	s.mu.Unlock()
	return ctx.Err()
}
func (s *sleeps) list() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.d...)
}

func newClient(t *testing.T, mod func(*Config), opts ...Option) (*Client, *sleeps) {
	t.Helper()
	cfg := baseCfg()
	if mod != nil {
		mod(&cfg)
	}
	c, err := New("test", cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}
	s := &sleeps{}
	c.sleep = s.fn
	return c, s
}

// flaky answers with status for the first n requests, then 200.
func flaky(n int, status int, hits *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if int(hits.Add(1)) <= n {
			w.WriteHeader(status)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
}

func get(t *testing.T, c *Client, target string) (*http.Response, error) {
	t.Helper()
	req, err := c.NewRequest(ctx, "GET", target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(req)
}

// ---- retries

func TestIdempotentRequestsAreRetriedWithGrowingBackoff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(2, 503, &hits))
	defer srv.Close()
	c, s := newClient(t, func(c *Config) { c.BackoffBase, c.BackoffMax = 100*time.Millisecond, time.Second }, BaseURL(srv.URL))
	resp, err := get(t, c, "/x")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	if hits.Load() != 3 {
		t.Fatalf("1 try + 2 retries, got %d", hits.Load())
	}
	d := s.list()
	if len(d) != 2 || d[1] < d[0] || d[0] < 80*time.Millisecond || d[0] > 120*time.Millisecond {
		t.Fatalf("exponential backoff with ±20%% jitter: %v", d)
	}
}

func TestUnsafeMethodsAreNotRetriedUnlessMadeSafe(t *testing.T) {
	cases := []struct {
		name   string
		opts   []Option
		header string
		want   int32
	}{
		{"plain POST: a retry could charge a card twice", nil, "", 1},
		{"POST with an Idempotency-Key", nil, "order-1", 3},
		{"RetryUnsafe", []Option{RetryUnsafe()}, "", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(flaky(5, 503, &hits))
			defer srv.Close()
			c, _ := newClient(t, nil, append(tc.opts, BaseURL(srv.URL))...)
			req, _ := c.NewRequest(ctx, "POST", "/pay", map[string]int{"amount": 5})
			if tc.header != "" {
				req.Header.Set("Idempotency-Key", tc.header)
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if hits.Load() != tc.want {
				t.Fatalf("hits=%d want %d", hits.Load(), tc.want)
			}
		})
	}
}

func TestRetriedRequestsReplayTheirBody(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		if hits.Add(1) == 1 {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	req, _ := c.NewRequest(ctx, "PUT", "/doc", map[string]string{"k": "v"})
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || bodies[0] != bodies[1] || !strings.Contains(bodies[1], `"k":"v"`) {
		t.Fatalf("the second attempt must send the same body: %q", bodies)
	}
}

func TestStreamingBodiesAreNeverRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(5, 503, &hits))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	pr, pw := io.Pipe()
	go func() { _, _ = pw.Write([]byte("data")); pw.Close() }()
	req, _ := c.NewRequest(ctx, "PUT", "/upload", pr)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("a body that cannot be replayed means one attempt only: %d", hits.Load())
	}
}

func TestRetryAfterIsHonoured(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
		}
	}))
	defer srv.Close()
	c, s := newClient(t, nil, BaseURL(srv.URL))
	resp, _ := get(t, c, "/")
	resp.Body.Close()
	if d := s.list(); len(d) != 1 || d[0] != 2*time.Second {
		t.Fatalf("the server asked for 2s: %v", d)
	}

	if got := retryAfter(&http.Response{Header: http.Header{"Retry-After": {"7200"}}}, time.Now()); got != 2*time.Hour {
		t.Fatalf("%v", got)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	date := now.Add(90 * time.Second).UTC().Format(http.TimeFormat)
	if got := retryAfter(&http.Response{Header: http.Header{"Retry-After": {date}}}, now); got != 90*time.Second {
		t.Fatalf("HTTP-date form: %v", got)
	}
	if got := retryAfter(&http.Response{Header: http.Header{"Retry-After": {"junk"}}}, now); got != 0 {
		t.Fatal("garbage is ignored")
	}
}

func TestAbsurdRetryAfterIsCapped(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "86400")
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	c, s := newClient(t, func(c *Config) { c.Timeout = 0 }, BaseURL(srv.URL))
	resp, _ := get(t, c, "/")
	resp.Body.Close()
	if d := s.list(); len(d) != 1 || d[0] != 30*time.Second {
		t.Fatalf("a hostile Retry-After must not park the caller for a day: %v", d)
	}
}

func TestNoRetryWhenWaitingWouldOutlastTheDeadline(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(503)
	}))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.Timeout = 500 * time.Millisecond }, BaseURL(srv.URL))
	resp, err := get(t, c, "/")
	if err != nil || resp.StatusCode != 503 || hits.Load() != 1 {
		t.Fatalf("return the 503 now instead of sleeping past the deadline: %v %v hits=%d", resp, err, hits.Load())
	}
	resp.Body.Close()
}

func TestExhaustedRetriesReturnTheLastResponse(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(99, 502, &hits))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	resp, err := get(t, c, "/")
	if err != nil || resp.StatusCode != 502 || hits.Load() != 3 {
		t.Fatalf("%v %v hits=%d", resp, err, hits.Load())
	}
	resp.Body.Close()
}

func TestConnectionErrorsAreRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close() // reset the connection mid-request
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	resp, err := get(t, c, "/")
	if err != nil || resp.StatusCode != 200 || hits.Load() != 2 {
		t.Fatalf("%v %v hits=%d", resp, err, hits.Load())
	}
	resp.Body.Close()

	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	c2, s := newClient(t, nil, BaseURL(url))
	if _, err := get(t, c2, "/"); err == nil {
		t.Fatal("connection refused is an error after the retries")
	}
	if len(s.list()) != 2 {
		t.Fatalf("it retried twice before giving up: %v", s.list())
	}
}

func TestCallerCancellationStopsRetriesAndIsNotADependencyFailure(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(99, 503, &hits))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.BreakerFailures = 2 }, BaseURL(srv.URL))
	cctx, cancel := context.WithCancel(ctx)
	c.sleep = func(ctx context.Context, d time.Duration) error { cancel(); return sleepCtx(ctx, time.Hour) }
	req, _ := c.NewRequest(cctx, "GET", "/", nil)
	if _, err := c.Do(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("no attempts after the caller gave up: %d", hits.Load())
	}
	// cancelled calls must not count against the dependency
	for range 5 {
		cc, cancel2 := context.WithCancel(ctx)
		cancel2()
		req, _ := c.NewRequest(cc, "GET", "/", nil)
		_, _ = c.Do(req)
	}
	if c.eps[0].br.State() != resilience.Closed {
		t.Fatal("a caller cancelling says nothing about the dependency's health")
	}
}

func TestAttemptTimeoutRetriesASlowTry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			time.Sleep(300 * time.Millisecond)
		}
		io.WriteString(w, "fast")
	}))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.AttemptTimeout = 60 * time.Millisecond }, BaseURL(srv.URL))
	resp, err := get(t, c, "/")
	if err != nil || resp.StatusCode != 200 || hits.Load() != 2 {
		t.Fatalf("a hung first try is abandoned and retried: %v %v hits=%d", resp, err, hits.Load())
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "fast" {
		t.Fatalf("%q", b)
	}
}

func TestOverallTimeoutBoundsTheWholeCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(time.Second) }))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.Timeout = 80 * time.Millisecond }, BaseURL(srv.URL))
	start := time.Now()
	if _, err := get(t, c, "/"); err == nil {
		t.Fatal("want a timeout")
	}
	if time.Since(start) > 700*time.Millisecond {
		t.Fatalf("took %v", time.Since(start))
	}
}

func TestTimeoutContextLivesUntilTheBodyIsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		io.WriteString(w, "late body")
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	resp, err := get(t, c, "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || string(b) != "late body" {
		t.Fatalf("returning from Do must not cancel the context the body is still being read with: %q %v", b, err)
	}
}

func TestRetryBudgetStopsRetryStorms(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(1000, 503, &hits))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.RetryBudget = 0; c.Retries = 3; c.BreakerFailures = 0 }, BaseURL(srv.URL))
	fakeNow := time.Now()
	c.now = func() time.Time { return fakeNow } // freeze time: the budget cannot refill
	c.budget.Clock = c.now
	for range 20 {
		resp, _ := get(t, c, "/")
		resp.Body.Close()
	}
	// 20 first tries, plus only the floor's single retry token
	if h := hits.Load(); h != 21 {
		t.Fatalf("with no budget a failing dependency must not receive extra load: %d requests for 20 calls", h)
	}
	if c.m.nDenied == 0 {
		t.Fatal("denied retries are counted")
	}
}

// ---- circuit breaker

func TestBreakerOpensFailsFastThenProbes(t *testing.T) {
	var hits atomic.Int32
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.Retries = 0; c.BreakerFailures = 3; c.BreakerCooldown = time.Minute }, BaseURL(srv.URL))
	clock := time.Now()
	c.now = func() time.Time { return clock }

	for range 3 {
		resp, _ := get(t, c, "/")
		resp.Body.Close()
	}
	before := hits.Load()
	if _, err := get(t, c, "/"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("the circuit is open: %v", err)
	}
	if hits.Load() != before {
		t.Fatal("an open circuit must reject without calling the dependency")
	}
	if c.eps[0].br.State() != resilience.Open {
		t.Fatal(c.eps[0].br.State())
	}

	clock = clock.Add(2 * time.Minute) // cooldown over: one probe goes through
	resp, err := get(t, c, "/")        // dependency still failing
	if err != nil || resp.StatusCode != 500 {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	if _, err := get(t, c, "/"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("a failed probe reopens the circuit: %v", err)
	}

	clock = clock.Add(2 * time.Minute)
	healthy.Store(true)
	resp, err = get(t, c, "/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", resp, err)
	}
	resp.Body.Close()
	if c.eps[0].br.State() != resilience.Closed {
		t.Fatal("a successful probe closes the circuit")
	}
	if _, err := get(t, c, "/"); err != nil {
		t.Fatalf("traffic flows again: %v", err)
	}
	if ErrCircuitOpen.HTTPStatus != 503 {
		t.Fatal("handlers returning ErrCircuitOpen answer 503")
	}
}

func TestOnlyOneProbeAtATime(t *testing.T) {
	clock := time.Now()
	b := resilience.NewBreaker(resilience.BreakerConfig{Failures: 1, Cooldown: time.Second, Clock: func() time.Time { return clock }})
	if p, ok := b.Allow(); ok {
		p.Record(false)
	}
	clock = clock.Add(2 * time.Second)
	allowed := 0
	var probe resilience.Permit
	for range 10 {
		if p, ok := b.Allow(); ok {
			probe = p
			allowed++
		}
	}
	if allowed != 1 {
		t.Fatalf("a half-open circuit admits a single probe, got %d", allowed)
	}
	probe.Release() // that probe was cancelled: no verdict
	if _, ok := b.Allow(); !ok {
		t.Fatal("releasing the probe slot lets the next caller probe")
	}
}

func TestBreakerDisabledAndPerHostForAbsoluteURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer good.Close()
	c, _ := newClient(t, func(c *Config) { c.Retries = 0; c.BreakerFailures = 2 }) // no base URL: absolute URLs only
	for range 2 {
		resp, _ := get(t, c, srv.URL+"/x")
		resp.Body.Close()
	}
	if _, err := get(t, c, srv.URL+"/x"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("%v", err)
	}
	resp, err := get(t, c, good.URL+"/x")
	if err != nil {
		t.Fatalf("one bad host must not open the circuit for another: %v", err)
	}
	resp.Body.Close()
}

// ---- endpoints

func TestRoundRobinAndFailover(t *testing.T) {
	var a, b atomic.Int32
	var bBroken atomic.Bool
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.Add(1); io.WriteString(w, "a") }))
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.Add(1)
		if bBroken.Load() {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, "b")
	}))
	defer srvA.Close()
	defer srvB.Close()
	c, _ := newClient(t, func(c *Config) { c.BreakerFailures = 2 }, BaseURL(srvA.URL, srvB.URL))
	for range 10 {
		resp, _ := get(t, c, "/")
		resp.Body.Close()
	}
	if a.Load() != 5 || b.Load() != 5 {
		t.Fatalf("requests alternate across endpoints: a=%d b=%d", a.Load(), b.Load())
	}
	bBroken.Store(true)
	for range 10 {
		resp, err := get(t, c, "/")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("a retry goes to the healthy endpoint, so callers do not see B's failures: %v %v", resp, err)
		}
		resp.Body.Close()
	}
	bAfter := b.Load()
	for range 10 {
		resp, _ := get(t, c, "/")
		resp.Body.Close()
	}
	if b.Load() != bAfter {
		t.Fatalf("once B's circuit is open it receives no traffic: %d -> %d", bAfter, b.Load())
	}
}

func TestBaseURLPathPrefixIsKept(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got.Store(r.URL.RequestURI()) }))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL+"/api/v2/"))
	resp, _ := get(t, c, "/users?limit=5")
	resp.Body.Close()
	if got.Load() != "/api/v2/users?limit=5" {
		t.Fatalf("%v", got.Load())
	}
}

func TestBadConfigurationIsReported(t *testing.T) {
	for _, bad := range []string{"", "payments.internal", "ftp://x", "http://"} {
		if _, err := New("x", baseCfg(), BaseURL(bad)); err == nil {
			t.Errorf("base URL %q must be rejected", bad)
		}
	}
	c, _ := New("x", baseCfg())
	req, _ := c.NewRequest(ctx, "GET", "/relative", nil)
	if _, err := c.Do(req); err == nil || !strings.Contains(err.Error(), "no base URL") {
		t.Fatalf("%v", err)
	}
}

// ---- tracing and propagation

func TestEachAttemptIsASpanAndContextIsForwarded(t *testing.T) {
	rec := tracetest.Install(t)
	var mu sync.Mutex
	var seen []http.Header
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		if hits.Add(1) == 1 {
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))

	rctx, parent := graft.StartSpan(graft.WithRequestID(ctx, "req-77"), graft.SpanServer, "GET /inbound")
	req, _ := c.NewRequest(rctx, "GET", "/things?token=SECRET", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	parent.End(nil)

	host := strings.TrimPrefix(srv.URL, "http://")
	spans := rec.Named("GET " + host)
	if len(spans) != 2 {
		t.Fatalf("one client span per attempt: %+v", rec.Spans())
	}
	root, _ := rec.Find("GET /inbound")
	for i, s := range spans {
		if s.Kind != graft.SpanClient || s.ParentID != root.SpanID || s.TraceID != root.TraceID || s.Attrs["http.request.resend_count"] != i {
			t.Fatalf("attempt %d: %+v", i, s)
		}
	}
	if spans[0].Err == nil || spans[0].Attrs["http.response.status_code"] != 503 || spans[1].Err != nil || spans[1].Attrs["http.response.status_code"] != 200 {
		t.Fatalf("a 5xx attempt is a failed span: %+v", spans)
	}
	if u := spans[0].Attrs["url.full"].(string); strings.Contains(u, "SECRET") || strings.Contains(u, "?") {
		t.Fatalf("query strings carry tokens and must stay out of spans: %q", u)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Fatalf("%d requests", len(seen))
	}
	for i, h := range seen {
		if want := root.TraceID + "/" + spans[i].SpanID; h.Get("Traceparent") != want {
			t.Fatalf("attempt %d must send its own span as the parent: %q want %q", i, h.Get("Traceparent"), want)
		}
		if h.Get("X-Request-Id") != "req-77" || !strings.HasPrefix(h.Get("User-Agent"), "graft-httpclient/test") {
			t.Fatalf("the callee's logs must correlate with ours: %v", h)
		}
	}
}

func TestExplicitRequestIDIsNotOverwritten(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got.Store(r.Header.Get("X-Request-ID")) }))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL), Header("X-Api-Key", "k"))
	req, _ := c.NewRequest(graft.WithRequestID(ctx, "ours"), "GET", "/", nil)
	req.Header.Set("X-Request-ID", "explicit")
	resp, _ := c.Do(req)
	resp.Body.Close()
	if got.Load() != "explicit" {
		t.Fatalf("%v", got.Load())
	}
}

// ---- typed helpers

type thing struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func TestTypedJSONHelpers(t *testing.T) {
	var mu sync.Mutex
	var lastBody, lastCT, lastQuery, lastHdr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastBody, lastCT, lastQuery, lastHdr = string(b), r.Header.Get("Content-Type"), r.URL.RawQuery, r.Header.Get("X-Tenant")
		mu.Unlock()
		switch r.URL.Path {
		case "/things/1":
			io.WriteString(w, `{"id":1,"name":"ada"}`)
		case "/things":
			w.WriteHeader(201)
			io.WriteString(w, `{"id":2,"name":"new"}`)
		case "/gone":
			w.WriteHeader(204)
		case "/missing":
			http.Error(w, `{"error":"no such thing"}`, 404)
		case "/bad":
			io.WriteString(w, `{not json`)
		}
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))

	got, err := Get[thing](ctx, c, "/things/1", WithQuery("expand", "owner"), WithQuery("expand", "tags"), WithHeader("X-Tenant", "acme"))
	if err != nil || got != (thing{1, "ada"}) {
		t.Fatalf("%+v %v", got, err)
	}
	mu.Lock()
	if lastQuery != "expand=owner&expand=tags" || lastHdr != "acme" {
		t.Fatalf("%q %q", lastQuery, lastHdr)
	}
	mu.Unlock()

	made, err := Post[thing](ctx, c, "/things", thing{Name: "new"}, IdempotencyKey("k1"))
	if err != nil || made.ID != 2 {
		t.Fatalf("%+v %v", made, err)
	}
	mu.Lock()
	if lastCT != "application/json" || !strings.Contains(lastBody, `"name":"new"`) {
		t.Fatalf("%q %q", lastCT, lastBody)
	}
	mu.Unlock()

	if v, err := Delete[thing](ctx, c, "/gone"); err != nil || v != (thing{}) {
		t.Fatalf("a 204 decodes to the zero value: %+v %v", v, err)
	}

	_, err = Get[thing](ctx, c, "/missing?secret=1")
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 404 || !se.NotFound() || !strings.Contains(se.Body, "no such thing") || strings.Contains(se.URL, "secret") {
		t.Fatalf("%v", err)
	}
	if !IsStatus(err, 404) || IsStatus(err, 500) {
		t.Fatal("IsStatus")
	}
	if _, err := Get[thing](ctx, c, "/bad"); err == nil || !strings.Contains(err.Error(), "decoding") {
		t.Fatalf("%v", err)
	}
}

func TestResponseSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"name":"`+strings.Repeat("x", 5000)+`"}`)
	}))
	defer srv.Close()
	c, _ := newClient(t, func(c *Config) { c.MaxResponseBytes = 1000 }, BaseURL(srv.URL))
	if _, err := Get[thing](ctx, c, "/"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("a misbehaving dependency must not be able to exhaust memory: %v", err)
	}
}

func TestRedirectsAreFollowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
			return
		}
		io.WriteString(w, `{"id":9,"name":"moved"}`)
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	if v, err := Get[thing](ctx, c, "/old"); err != nil || v.ID != 9 {
		t.Fatalf("%+v %v", v, err)
	}
}

// ---- private network guard

func TestBlockPrivateNetworks(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close() // 127.0.0.1: loopback

	open, _ := newClient(t, nil, BaseURL(srv.URL))
	if resp, err := get(t, open, "/"); err != nil {
		t.Fatalf("by default loopback is reachable: %v", err)
	} else {
		resp.Body.Close()
	}

	guarded, s := newClient(t, nil, BaseURL(srv.URL), BlockPrivateNetworks())
	before := hits.Load()
	_, err := get(t, guarded, "/")
	var blocked *blockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("want a blocked-address error: %v", err)
	}
	if hits.Load() != before || len(s.list()) != 0 {
		t.Fatal("the connection must never be made, and a policy refusal is not retried")
	}
	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "192.168.0.9", "172.16.5.5", "169.254.169.254", "::1", "fe80::1", "fd00::1", "0.0.0.0", "::ffff:10.0.0.1"} {
		if a, err := parseAddr(ip); err != nil || !blockedAddress(a) {
			t.Errorf("%s must be blocked", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111"} {
		if a, _ := parseAddr(ip); blockedAddress(a) {
			t.Errorf("%s is public and must be allowed", ip)
		}
	}
}

// ---- std client interop, metrics, module

func TestHTTPClientGetsTheSameResilience(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(1, 503, &hits))
	defer srv.Close()
	c, _ := newClient(t, nil)
	resp, err := c.HTTPClient().Get(srv.URL)
	if err != nil || resp.StatusCode != 200 || hits.Load() != 2 {
		t.Fatalf("libraries handed this client are retried too: %v %v hits=%d", resp, err, hits.Load())
	}
	resp.Body.Close()
}

func TestMetrics(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(flaky(1, 503, &hits))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	resp, _ := get(t, c, "/")
	resp.Body.Close()
	got := map[string]float64{}
	for _, s := range c.samples() {
		key := s.Name
		if st := s.Labels["status"]; st != "" {
			key += "/" + st
		}
		got[key] = s.Value
		if s.Labels["client"] != "test" {
			t.Fatalf("every sample is labelled with its client: %+v", s)
		}
	}
	if got["http_client_requests_total/503"] != 1 || got["http_client_requests_total/200"] != 1 || got["http_client_retries_total"] != 1 || got["http_client_request_seconds_count"] != 2 {
		t.Fatalf("%v", got)
	}
	if v, ok := got["http_client_circuit_open"]; !ok || v != 0 {
		t.Fatalf("%v", got)
	}
}

func TestModuleAndDefaults(t *testing.T) {
	var f *Factory
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{"httpclient": map[string]any{"retries": 4}})), Module(),
		graft.NewModule("t", graft.Invoke(func(x *Factory) { f = x })))
	if err != nil {
		t.Fatal(err)
	}
	_ = app
	c, err := f.Client("payments", BaseURL("https://payments.internal"))
	if err != nil {
		t.Fatal(err)
	}
	if c.o.cfg.Retries != 4 || c.o.cfg.AttemptTimeout != 5*time.Second || c.o.cfg.Timeout != 15*time.Second {
		t.Fatalf("clients start from the configured defaults: %+v", c.o.cfg)
	}
	if len(f.Metrics()) == 0 {
		t.Fatal("the factory reports its clients' metrics")
	}
	tr := defaultTransport(false)
	if tr.MaxIdleConnsPerHost < 10 {
		t.Fatal("a pool of 2 idle connections per host (net/http's default) forces reconnects under load")
	}
	bad := config.FromMap(map[string]any{"httpclient": map[string]any{"retries": 99, "retry_budget": 2, "backoff_base": "0s"}})
	_, err = graft.New(graft.WithLogger(quiet), graft.WithConfig(bad), Module())
	for _, want := range []string{"httpclient.retries", "httpclient.retry_budget", "httpclient.backoff_base"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %s in %v", want, err)
		}
	}
}

func TestForwardTenantIsOptIn(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("X-Tenant") + "|" + r.Header.Get("X-Org"))
		w.WriteHeader(200)
	}))
	defer srv.Close()
	ctx := graft.WithTenant(context.Background(), "acme")
	call := func(c *Client, hdr ...string) string {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/", nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return got.Load().(string)
	}
	plain, _ := newClient(t, nil)
	if v := call(plain); v != "|" {
		t.Fatalf("by default the tenant is not sent to anyone: %q", v)
	}
	fwd, _ := newClient(t, nil, ForwardTenant("X-Tenant"))
	if v := call(fwd); v != "acme|" {
		t.Fatalf("%q", v)
	}
	if v := call(fwd, "X-Tenant", "explicit"); v != "explicit|" {
		t.Fatalf("a header the caller set is respected: %q", v)
	}
	other, _ := newClient(t, nil, ForwardTenant("X-Org"))
	if v := call(other); v != "|acme" {
		t.Fatalf("the header name is configurable: %q", v)
	}
	noTenant := context.Background()
	req, _ := http.NewRequestWithContext(noTenant, "GET", srv.URL+"/", nil)
	if resp, err := fwd.Do(req); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
	}
	if got.Load().(string) != "|" {
		t.Fatal("nothing to forward without a tenant")
	}
}

func TestBlockedRangesBeyondTheObviousOnes(t *testing.T) {
	for _, ip := range []string{
		"100.64.0.1", "100.100.100.200", // shared address space: some clouds put their metadata service here
		"0.1.2.3",     // 0.0.0.0/8: Linux routes it to this host
		"192.0.0.192", // a cloud metadata address
		"198.18.0.1", "240.0.0.1", "255.255.255.255", "192.0.2.1", "203.0.113.5",
		"64:ff9b::7f00:1",                      // NAT64 translating to 127.0.0.1
		"2002:7f00:1::1",                       // 6to4 embedding 127.0.0.1
		"2001:0:4136:e378:8000:63bf:3fff:fdd2", // Teredo
		"fec0::1", "::ffff:100.64.0.1", "fe80::1%eth0", "ff02::1", "2001:db8::1",
	} {
		a, err := parseAddr(ip)
		if err != nil {
			t.Fatalf("%s: %v", ip, err)
		}
		if !blockedAddress(a) {
			t.Errorf("%s must be blocked", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "93.184.216.34", "100.63.255.255", "100.128.0.1", "198.20.0.1", "2606:4700:4700::1111", "2a00:1450:4001::1"} {
		a, _ := parseAddr(ip)
		if blockedAddress(a) {
			t.Errorf("%s is public and must be allowed", ip)
		}
	}
}

func TestTheGuardIsNotBypassedThroughAProxy(t *testing.T) {
	if defaultTransport(true).Proxy != nil {
		t.Fatal("a proxy resolves and connects to the destination where the guard cannot see it: a guarded client must not use one")
	}
	if defaultTransport(false).Proxy == nil {
		t.Fatal("an unguarded client keeps honouring HTTP_PROXY")
	}
}

// A Graft service answers with the response envelope: EnvelopeData decodes its
// data, and a failure envelope's code and message reach the StatusError.
func TestEnvelopeData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ok":
			_, _ = io.WriteString(w, `{"status":"success","msg":"","code":"OK","request_id":"r","trace_id":"","data":{"name":"ada"}}`)
		case "/empty":
			_, _ = io.WriteString(w, `{"status":"success","msg":"","code":"OK","request_id":"r","trace_id":"","data":null}`)
		case "/bare":
			_, _ = io.WriteString(w, `{"name":"ada"}`)
		default:
			w.WriteHeader(409)
			_, _ = io.WriteString(w, `{"status":"failure","msg":"email already registered","code":"EMAIL_TAKEN","request_id":"r","trace_id":"","data":null}`)
		}
	}))
	defer srv.Close()
	c, _ := newClient(t, nil, BaseURL(srv.URL))
	type thing struct{ Name string }
	ctx := context.Background()
	if v, err := Get[thing](ctx, c, "/ok", EnvelopeData()); err != nil || v.Name != "ada" {
		t.Fatalf("%+v %v", v, err)
	}
	if v, err := Get[thing](ctx, c, "/empty", EnvelopeData()); err != nil || v.Name != "" {
		t.Fatalf("null data is the zero value: %+v %v", v, err)
	}
	if _, err := Get[thing](ctx, c, "/bare", EnvelopeData()); err == nil {
		t.Fatal("a body that is not an envelope is an error")
	}
	if v, err := Get[thing](ctx, c, "/bare"); err != nil || v.Name != "ada" {
		t.Fatalf("without the option the body is decoded as it is: %+v %v", v, err)
	}
	_, err := Get[thing](ctx, c, "/taken", EnvelopeData())
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 409 || se.Code != "EMAIL_TAKEN" || se.Msg != "email already registered" {
		t.Fatalf("%v", err)
	}
}
