package actuator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/Octophyn/graft/web"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// ---- metrics registry

func render(t *testing.T, m *Metrics, cs ...Collector) string {
	t.Helper()
	var sb strings.Builder
	if err := m.WriteText(&sb, cs...); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

func TestMetricsExposition(t *testing.T) {
	m := NewMetrics()
	m.Counter("orders_total", "Orders.", "channel").With("web").Add(2)
	m.Counter("orders_total", "Orders.", "channel").With(`a"b\c`).Inc() // same family, escaped label
	m.Gauge("queue_depth", "Depth.").With().Set(7)
	h := m.Histogram("latency_seconds", "Latency.", []float64{0.1, 1}, "op").With("get")
	h.Observe(0.05)
	h.Observe(0.5)
	h.Observe(5)
	out := render(t, m)
	for _, want := range []string{
		"# HELP orders_total Orders.\n# TYPE orders_total counter\n",
		`orders_total{channel="a\"b\\c"} 1` + "\n",
		`orders_total{channel="web"} 2` + "\n",
		"# TYPE queue_depth gauge\nqueue_depth 7\n",
		`latency_seconds_bucket{op="get",le="0.1"} 1` + "\n",
		`latency_seconds_bucket{op="get",le="1"} 2` + "\n", // cumulative
		`latency_seconds_bucket{op="get",le="+Inf"} 3` + "\n",
		`latency_seconds_sum{op="get"} 5.55` + "\n",
		`latency_seconds_count{op="get"} 3` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestMetricsCollectorsAndGuards(t *testing.T) {
	m := NewMetrics()
	out := render(t, m, func() []graft.MetricSample {
		return []graft.MetricSample{
			{Name: "db_open", Help: "Open.", Kind: graft.Gauge, Labels: map[string]string{"driver": "a"}, Value: 3},
			{Name: "db_open", Kind: graft.Gauge, Labels: map[string]string{"driver": "b"}, Value: 4},
		}
	})
	if strings.Count(out, "# TYPE db_open") != 1 || !strings.Contains(out, `db_open{driver="a"} 3`) || !strings.Contains(out, `db_open{driver="b"} 4`) {
		t.Fatalf("%s", out)
	}
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected panic", name)
			}
		}()
		f()
	}
	mustPanic("bad metric name", func() { m.Counter("bad-name", "") })
	mustPanic("bad label name", func() { m.Counter("ok", "", "bad-label") })
	mustPanic("type clash", func() { m.Counter("x", ""); m.Gauge("x", "") })
	mustPanic("label count", func() { m.Counter("y", "", "a").With("1", "2") })
	mustPanic("negative counter", func() { m.Counter("z", "").With().Add(-1) })
	mustPanic("unsorted buckets", func() { m.Histogram("h", "", []float64{2, 1}) })
}

func TestMetricsConcurrentUpdates(t *testing.T) {
	m := NewMetrics()
	c := m.Counter("c_total", "").With()
	h := m.Histogram("h_seconds", "", nil).With()
	done := make(chan struct{})
	for range 8 {
		go func() {
			for range 1000 {
				c.Inc()
				h.Observe(0.01)
			}
			done <- struct{}{}
		}()
	}
	for range 8 {
		<-done
	}
	out := render(t, m)
	if !strings.Contains(out, "c_total 8000\n") || !strings.Contains(out, "h_seconds_count 8000\n") {
		t.Fatalf("lost updates:\n%s", out)
	}
}

// ---- HTTP middleware

func TestHTTPMiddlewareRecordsRoutesNotPaths(t *testing.T) {
	m := NewMetrics()
	r := web.NewRouter()
	r.Use(web.Recover(quiet), m.HTTP()) // Recover outside, as in the real stack
	web.Get(r, "/users/{id}", web.Endpoint[idReq, web.Empty]{Run: func(context.Context, idReq) (web.Empty, error) { return web.Empty{}, nil }})
	web.Get(r, "/boom", web.Endpoint[web.Empty, web.Empty]{Run: func(context.Context, web.Empty) (web.Empty, error) { panic("x") }})
	for _, p := range []string{"/users/1", "/users/2", "/users/3", "/nope", "/boom"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}
	out := render(t, m)
	for _, want := range []string{
		`http_server_requests_total{method="GET",route="/users/{id}",status="200"} 3`,
		`http_server_requests_total{method="GET",route="unmatched",status="404"} 1`,
		`http_server_requests_total{method="GET",route="/boom",status="500"} 1`, // panics count as 500
		`http_server_request_duration_seconds_count{method="GET",route="/users/{id}",status="200"} 3`,
		"http_server_active_requests 0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, `/users/1`) {
		t.Fatal("raw paths must never become labels: unbounded cardinality")
	}
}

type idReq struct{ ID web.Path[int] }

func TestHTTPMiddlewareDoesNotAllocateInSteadyState(t *testing.T) {
	m := NewMetrics()
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h = m.HTTP()(h)
	req := httptest.NewRequest("GET", "/x", nil)
	req.Pattern = "GET /x"
	w := &discard{h: http.Header{}}
	h.ServeHTTP(w, req) // create the series
	if n := testing.AllocsPerRun(200, func() { h.ServeHTTP(w, req) }); n > 0 {
		t.Fatalf("steady-state metrics middleware allocates %v times per request", n)
	}
}

type discard struct{ h http.Header }

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }
func (d *discard) WriteHeader(int)             {}

// ---- health

func newApp(t *testing.T, cfg map[string]any, profile string, extra ...graft.Option) *graft.App {
	t.Helper()
	opts := append([]graft.Option{graft.WithLogger(quiet), graft.Profile(profile),
		graft.WithConfig(config.FromMap(cfg)), web.Module(), Module()}, extra...)
	app, err := graft.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func start(t *testing.T, app *graft.App) {
	t.Helper()
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
}

func get(t *testing.T, base, path string, hdr ...string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", base+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func serverURL(t *testing.T, app *graft.App) string {
	t.Helper()
	var s *web.Server
	if err := app.Container().Invoke(func(srv *web.Server) { s = srv }); err != nil {
		t.Fatal(err)
	}
	return "http://" + s.Addr()
}

type flakyDep struct{ err atomic.Pointer[error] }

func (f *flakyDep) HealthName() string { return "broker" }
func (f *flakyDep) HealthCheck(context.Context) error {
	if e := f.err.Load(); e != nil {
		return *e
	}
	return nil
}

func TestReadinessLifecycleAndChecks(t *testing.T) {
	dep := &flakyDep{}
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}, "actuator": map[string]any{"cache_ttl": "0s", "check_timeout": "200ms"}}, "dev",
		graft.NewModule("deps",
			graft.Provide(func() *flakyDep { return dep }), // discovered via graft.HealthChecker
			graft.Invoke(func(h *Health) {
				h.Add("custom", func(ctx context.Context) error { return nil })
				h.Add("slow", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
				h.Add("panicky", func(context.Context) error { panic("bug in check") })
			})))
	start(t, app)
	base := serverURL(t, app)

	code, body, _ := get(t, base, "/readyz")
	var res Result
	_ = json.Unmarshal(dataOf(body), &res)
	if code != 503 || res.Status != Down {
		t.Fatalf("slow and panicky checks fail readiness: %d %s", code, body)
	}
	if !strings.Contains(body, `"status":"failure"`) || !strings.Contains(body, `"code":"HEALTH_DOWN"`) {
		t.Fatalf("a DOWN probe is a failure envelope carrying the report: %s", body)
	}
	if res.Components["broker"].Status != Up || res.Components["custom"].Status != Up {
		t.Fatalf("healthy checks stay UP: %s", body)
	}
	if !strings.Contains(res.Components["slow"].Error, "timed out") || !strings.Contains(res.Components["panicky"].Error, "panicked") {
		t.Fatalf("dev shows details: %s", body)
	}

	// liveness ignores dependencies by design
	if code, body, _ := get(t, base, "/healthz"); code != 200 || !strings.Contains(body, `"UP"`) {
		t.Fatalf("%d %s", code, body)
	}
	if code, _, _ := get(t, base, "/startupz"); code != 200 {
		t.Fatalf("startup %d", code)
	}

	// a discovered dependency going down flips readiness
	boom := errors.New("connection refused")
	dep.err.Store(&boom)
	if r := healthOf(t, app).Readiness(context.Background()); r.Components["broker"].Status != Down {
		t.Fatalf("broker down must show: %+v", r)
	}
}

func healthOf(t *testing.T, app *graft.App) *Health {
	var h *Health
	if err := app.Container().Invoke(func(x *Health) { h = x }); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestReadinessFlipsImmediatelyOnShutdown(t *testing.T) {
	var h *Health
	var duringStop Result
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev",
		graft.NewModule("probe",
			graft.Invoke(func(x *Health) { h = x }),
			graft.OnStop(func(ctx context.Context) error { duringStop = h.Readiness(ctx); return nil })))
	if r := h.Startup(); r.Status != Down {
		t.Fatalf("before start: %+v", r)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := h.Readiness(context.Background()); r.Status != Up {
		t.Fatalf("%+v", r)
	}
	_ = app.Stop(context.Background())
	if duringStop.Status != Down || !strings.Contains(duringStop.Components["lifecycle"].Error, "stopping") {
		t.Fatalf("readiness must be DOWN as soon as shutdown begins, so load balancers drain: %+v", duringStop)
	}
}

func TestHealthDetailsHiddenInProd(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}, "actuator": map[string]any{"cache_ttl": "0s"}}, "prod",
		graft.NewModule("c", graft.Invoke(func(h *Health) {
			h.Add("db", func(context.Context) error { return errors.New("password authentication failed for user admin") })
		})))
	start(t, app)
	code, body, _ := get(t, serverURL(t, app), "/readyz")
	if code != 503 || strings.Contains(body, "password") || strings.Contains(body, "error") {
		t.Fatalf("failure messages can leak internals and are hidden outside dev: %d %s", code, body)
	}
}

func TestHealthResultsAreCached(t *testing.T) {
	var calls atomic.Int32
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}, "actuator": map[string]any{"cache_ttl": "10s"}}, "dev",
		graft.NewModule("c", graft.Invoke(func(h *Health) {
			h.Add("counted", func(context.Context) error { calls.Add(1); return nil })
		})))
	start(t, app)
	base := serverURL(t, app)
	for range 5 {
		get(t, base, "/readyz")
	}
	if calls.Load() != 1 {
		t.Fatalf("probes must not hammer dependencies: check ran %d times", calls.Load())
	}
}

// ---- end to end: metrics, management endpoints, access control

func addPing(r *web.Router) {
	web.Get(r, "/ping", web.Endpoint[web.Empty, map[string]string]{
		Name: "ping", Run: func(context.Context, web.Empty) (map[string]string, error) {
			return map[string]string{"pong": "yes"}, nil
		}})
}

func TestMetricsEndpointEndToEnd(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev", graft.NewModule("t", graft.Invoke(addPing)))
	start(t, app)
	base := serverURL(t, app)
	for range 3 {
		get(t, base, "/ping")
	}
	code, body, hdr := get(t, base, "/metrics")
	if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("%d %v", code, hdr)
	}
	for _, want := range []string{
		`http_server_requests_total{method="GET",route="/ping",status="200"} 3`,
		"go_goroutines ", "go_heap_objects_bytes ", "go_heap_live_bytes ", "process_uptime_seconds ", `graft_app_info{go_version="`,
		`name="app"`, `profile="dev"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// management endpoints do not appear in the app's own API docs
	_, api, _ := get(t, base, "/_graft/docs/api.json")
	if strings.Contains(api, "actuator.") || strings.Contains(api, "/healthz") {
		t.Fatal("actuator endpoints must be hidden from the API descriptor")
	}
}

func TestInspectionEndpointsInDev(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev", graft.NewModule("t", graft.Invoke(addPing)))
	start(t, app)
	base := serverURL(t, app)
	_, info, _ := get(t, base, "/_graft/info")
	if !strings.Contains(info, `"state":"ready"`) || !strings.Contains(info, `"go_version"`) {
		t.Fatalf("%s", info)
	}
	_, beans, _ := get(t, base, "/_graft/beans")
	if !strings.Contains(beans, "web.Server") || !strings.Contains(beans, "actuator.Health") {
		t.Fatalf("%s", beans)
	}
	_, cfg, _ := get(t, base, "/_graft/config")
	if !strings.Contains(cfg, `"server.port"`) || !strings.Contains(cfg, `"source"`) {
		t.Fatalf("%s", cfg)
	}
	_, routes, _ := get(t, base, "/_graft/routes")
	if !strings.Contains(routes, `"/ping"`) || strings.Contains(routes, "healthz") {
		t.Fatalf("%s", routes)
	}
	if code, body, _ := get(t, base, "/_graft/pprof/heap?debug=1"); code != 200 || !strings.Contains(body, "heap profile") {
		t.Fatalf("%d %.80s", code, body)
	}
	if code, body, _ := get(t, base, "/_graft/pprof"); code != 200 || !strings.Contains(body, "heap") {
		t.Fatalf("%d %s", code, body)
	}
}

type fakeMigrations struct{}

func (fakeMigrations) MigrationReports(context.Context) []any {
	return []any{map[string]any{"datasource": "default", "pending": 2}}
}

func TestMigrationsEndpoint(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev",
		graft.NewModule("m", graft.Provide(func() fakeMigrations { return fakeMigrations{} }), graft.Invoke(func(fakeMigrations) {})))
	start(t, app)
	base := serverURL(t, app)
	code, body, _ := get(t, base, "/_graft/migrations")
	if code != 200 || !strings.Contains(body, `"datasource":"default"`) || !strings.Contains(body, `"pending":2`) {
		t.Fatalf("%d %s", code, body)
	}
	bare := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev")
	start(t, bare)
	if _, body, _ := get(t, serverURL(t, bare), "/_graft/migrations"); !strings.Contains(body, `"datasources":[]`) {
		t.Fatalf("an application without a database reports an empty list: %s", body)
	}
}

func TestLogLevelAtRuntime(t *testing.T) {
	// Managed logger: no WithLogger, so Graft owns the level.
	app, err := graft.New(graft.Profile("dev"), graft.WithConfig(config.FromMap(map[string]any{"server": map[string]any{"port": 0}})), web.Module(), Module())
	if err != nil {
		t.Fatal(err)
	}
	start(t, app)
	base := serverURL(t, app)
	if _, body, _ := get(t, base, "/_graft/loggers"); !strings.Contains(body, `"level":"info"`) || !strings.Contains(body, `"managed":true`) {
		t.Fatalf("%s", body)
	}
	put := func(body string) (int, string) {
		req, _ := http.NewRequest("PUT", base+"/_graft/loggers", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := put(`{"level":"debug"}`); code != 200 || !strings.Contains(body, `"level":"debug"`) {
		t.Fatalf("%d %s", code, body)
	}
	if app.LogLevel().Level() != slog.LevelDebug {
		t.Fatal("the live logger's level must change")
	}
	if code, _ := put(`{"level":"loud"}`); code != 422 {
		t.Fatalf("invalid level: %d", code)
	}

	// A custom logger cannot be controlled: say so instead of pretending.
	custom := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev")
	start(t, custom)
	cb := serverURL(t, custom)
	req, _ := http.NewRequest("PUT", cb+"/_graft/loggers", strings.NewReader(`{"level":"debug"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 409 {
		t.Fatalf("custom logger: %d", res.StatusCode)
	}
}

func TestSensitiveEndpointsNeedTokenOutsideDev(t *testing.T) {
	// prod without a token: sensitive endpoints do not exist, probes and metrics do.
	prod := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "prod")
	start(t, prod)
	base := serverURL(t, prod)
	if code, _, _ := get(t, base, "/_graft/config"); code != 404 {
		t.Fatalf("sensitive endpoints are off in prod by default: %d", code)
	}
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		if code, _, _ := get(t, base, p); code != 200 {
			t.Fatalf("%s: %d", p, code)
		}
	}

	// prod with a token: enabled, and protected.
	tok := "0123456789abcdef-secret"
	secured := newApp(t, map[string]any{"server": map[string]any{"port": 0}, "actuator": map[string]any{"token": tok}}, "prod")
	start(t, secured)
	sb := serverURL(t, secured)
	if code, _, hdr := get(t, sb, "/_graft/config"); code != 401 || hdr.Get("WWW-Authenticate") == "" {
		t.Fatalf("missing token: %d", code)
	}
	if code, _, _ := get(t, sb, "/_graft/config", "Authorization", "Bearer wrong-token-0000000"); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	code, body, _ := get(t, sb, "/_graft/config", "Authorization", "Bearer "+tok)
	if code != 200 || strings.Contains(body, tok) {
		t.Fatalf("authorised, and the token itself is masked: %d %s", code, body)
	}
	if code, _, _ := get(t, sb, "/readyz"); code != 200 {
		t.Fatal("probes must stay open for the orchestrator")
	}
}

func TestSeparateManagementPort(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}, "actuator": map[string]any{"port": 18091 + int(time.Now().UnixNano()%500)}}, "dev",
		graft.NewModule("t", graft.Invoke(addPing)))
	start(t, app)
	var mg *Management
	_ = app.Container().Invoke(func(m *Management) { mg = m })
	mbase := "http://" + mg.Addr()
	main := serverURL(t, app)
	if code, _, _ := get(t, mbase, "/readyz"); code != 200 {
		t.Fatalf("management port: %d", code)
	}
	if code, body, _ := get(t, mbase, "/metrics"); code != 200 || !strings.Contains(body, "http_server_requests_total") {
		t.Fatalf("%d", code)
	}
	if code, _, _ := get(t, main, "/readyz"); code != 404 {
		t.Fatalf("management endpoints must not be on the public port: %d", code)
	}
	if code, _, _ := get(t, mbase, "/ping"); code != 404 {
		t.Fatalf("the application API must not be on the management port: %d", code)
	}
}

func TestConfigValidation(t *testing.T) {
	_, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{"actuator": map[string]any{"token": "short", "sensitive": "maybe"}})), web.Module(), Module())
	if err == nil || !strings.Contains(err.Error(), "actuator.token") || !strings.Contains(err.Error(), "actuator.sensitive") {
		t.Fatalf("%v", err)
	}
}

func TestRegistryIsAMetricsSourceAndHistogramsRenderOnce(t *testing.T) {
	m := NewMetrics()
	m.Counter("orders_total", "Orders.", "channel").With("web").Add(3)
	h := m.Histogram("latency_seconds", "Latency.", []float64{0.1, 1}, "op").With("get")
	h.Observe(0.05)
	h.Observe(0.5)
	h.Observe(7)
	got := map[string]graft.MetricSample{}
	for _, s := range m.Metrics() {
		got[s.Name] = s
	}
	hs := got["latency_seconds"]
	if hs.Kind != graft.Histogram || fmt.Sprint(hs.Buckets) != "[0.1 1]" || fmt.Sprint(hs.BucketCounts) != "[1 1 1]" || hs.Count != 3 || hs.Sum < 7.5 || hs.Labels["op"] != "get" {
		t.Fatalf("a histogram sample carries its distribution: %+v", hs)
	}
	if got["orders_total"].Value != 3 || got["orders_total"].Labels["channel"] != "web" {
		t.Fatalf("%+v", got["orders_total"])
	}
	// A component histogram renders in the Prometheus text exactly like a registry one.
	var sb strings.Builder
	_ = NewMetrics().WriteText(&sb, func() []graft.MetricSample { return []graft.MetricSample{hs} })
	for _, want := range []string{`latency_seconds_bucket{op="get",le="0.1"} 1`, `latency_seconds_bucket{op="get",le="1"} 2`, `latency_seconds_bucket{op="get",le="+Inf"} 3`, `latency_seconds_count{op="get"} 3`} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("missing %q in:\n%s", want, sb.String())
		}
	}
}

func TestMetricsEndpointReportsEachFamilyOnce(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev", graft.NewModule("t", graft.Invoke(addPing)))
	start(t, app)
	base := serverURL(t, app)
	get(t, base, "/ping")
	_, body, _ := get(t, base, "/metrics")
	for _, name := range []string{"http_server_requests_total", "go_goroutines", "graft_app_info", "http_server_request_duration_seconds"} {
		if n := strings.Count(body, "# TYPE "+name+" "); n != 1 {
			t.Errorf("%s is declared %d times: a family reported by both the registry and a component would break scrapers", name, n)
		}
	}
}

// ---- security review

type logSink struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *logSink) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

func startWithLogs(t *testing.T, cfg map[string]any, profile string) string {
	t.Helper()
	sink := &logSink{}
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(sink, nil))), graft.Profile(profile),
		graft.WithConfig(config.FromMap(cfg)), web.Module(), Module())
	if err != nil {
		t.Fatal(err)
	}
	_ = app
	return sink.String()
}

func TestOpenManagementEndpointsAreWarnedAbout(t *testing.T) {
	const marker = "open without a token"
	if logs := startWithLogs(t, map[string]any{}, "dev"); !strings.Contains(logs, marker) {
		t.Fatalf("pprof, config and log-level control with no token on the application's own listener must be called out:\n%s", logs)
	}
	if logs := startWithLogs(t, map[string]any{"actuator": map[string]any{"token": "0123456789abcdef-token"}}, "dev"); strings.Contains(logs, marker) {
		t.Fatalf("with a token there is nothing to warn about:\n%s", logs)
	}
	if logs := startWithLogs(t, map[string]any{"actuator": map[string]any{"port": 19091, "host": "127.0.0.1"}}, "dev"); strings.Contains(logs, marker) {
		t.Fatalf("a loopback-only management port is not exposed:\n%s", logs)
	}
	if logs := startWithLogs(t, map[string]any{"actuator": map[string]any{"port": 19092}}, "dev"); !strings.Contains(logs, marker) {
		t.Fatalf("a management port on every interface is exposed:\n%s", logs)
	}
	if logs := startWithLogs(t, map[string]any{}, "prod"); strings.Contains(logs, marker) {
		t.Fatalf("in prod the endpoints are off without a token, so there is nothing open:\n%s", logs)
	}
}

func TestTokenCheckGivesNothingAwayAboutTheToken(t *testing.T) {
	const token = "0123456789abcdef-token"
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}, "actuator": map[string]any{"token": token}}, "dev", graft.NewModule("t", graft.Invoke(addPing)))
	start(t, app)
	base := serverURL(t, app)
	for name, auth := range map[string]string{
		"missing":          "",
		"wrong":            "Bearer " + strings.Repeat("x", len(token)),
		"a prefix of it":   "Bearer " + token[:10],
		"a longer one":     "Bearer " + token + "extra",
		"another scheme":   "Basic " + token,
		"lowercase scheme": "bearer " + token,
	} {
		hdr := []string{}
		if auth != "" {
			hdr = []string{"Authorization", auth}
		}
		if code, _, _ := get(t, base, "/_graft/info", hdr...); code != 401 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _, _ := get(t, base, "/_graft/info", "Authorization", "Bearer "+token); code != 200 {
		t.Fatalf("%d", code)
	}
}

func TestHTTPMiddlewareCountsDeprecatedCalls(t *testing.T) {
	m := NewMetrics()
	r := web.NewRouter()
	r.Use(m.HTTP())
	run := func(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil }
	web.Get(r, "/old", web.Endpoint[web.Empty, web.Empty]{Public: true, Run: run, Deprecated: &web.Deprecation{Sunset: "2027-01-01"}})
	web.Get(r, "/new", web.Endpoint[web.Empty, web.Empty]{Public: true, Run: run})
	for _, p := range []string{"/old", "/old", "/new"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}
	out := render(t, m)
	if !strings.Contains(out, `http_server_deprecated_requests_total{method="GET",route="/old"} 2`) ||
		strings.Contains(out, `deprecated_requests_total{method="GET",route="/new"}`) {
		t.Fatalf("deprecated counter wrong:\n%s", out)
	}
}

func TestRoutesShowVersionAndDeprecation(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "dev", graft.NewModule("t", graft.Invoke(func(r *web.Router) {
		run := func(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil }
		v1 := r.Version("v1", web.GroupDeprecated(web.Deprecation{Sunset: "2027-06-30"}))
		web.Get(v1, "/orders", web.Endpoint[web.Empty, web.Empty]{Public: true, Run: run})
	})))
	start(t, app)
	_, routes, _ := get(t, serverURL(t, app), "/_graft/routes")
	if !strings.Contains(routes, `"version":"v1"`) || !strings.Contains(routes, `"deprecated":true`) || !strings.Contains(routes, `"sunset":"2027-06-30"`) {
		t.Fatalf("%s", routes)
	}
}

// dataOf returns the raw data of a response envelope.
func dataOf(body string) []byte {
	var env web.Envelope[json.RawMessage]
	_ = json.Unmarshal([]byte(body), &env)
	return env.Data
}
