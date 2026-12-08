package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func snap(t *testing.T, text string) *snapshot {
	t.Helper()
	s, err := parseMetrics(strings.NewReader(text), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseMetrics(t *testing.T) {
	s := snap(t, `# HELP x help
# TYPE x counter
x{a="1",b="q\"uote\\d",c="line\nbreak"} 3
y 4.5 1700000000
z{le="+Inf"} +Inf
`)
	x := s.byName["x"][0]
	if x.value != 3 || x.labels["b"] != `q"uote\d` || x.labels["c"] != "line\nbreak" {
		t.Fatalf("%+v", x)
	}
	if v, _ := s.total("y"); v != 4.5 {
		t.Fatal(v)
	}
	if !math.IsInf(s.byName["z"][0].value, 1) {
		t.Fatal("+Inf")
	}
	for _, bad := range []string{`x{a="1" 3`, `x{a=1} 3`, `x`, `x{a="1"}`} {
		if _, err := parseMetrics(strings.NewReader(bad), time.Now()); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestQuantileFromBucketIncreases(t *testing.T) {
	old := snap(t, `h_bucket{r="a",le="0.1"} 100
h_bucket{r="a",le="1"} 100
h_bucket{r="a",le="+Inf"} 100
`)
	// in the window: 50 under 0.1s, 50 between 0.1s and 1s
	cur := snap(t, `h_bucket{r="a",le="0.1"} 150
h_bucket{r="a",le="1"} 200
h_bucket{r="a",le="+Inf"} 200
`)
	p := quantile(old, cur, "h", 0.95, "r")["a"]
	if math.Abs(p-0.91) > 0.001 {
		t.Fatalf("p95 %v, want 0.91 (interpolated in the 0.1-1 bucket)", p)
	}
	if p := quantile(nil, cur, "h", 0.5, "r")["a"]; p <= 0 || p > 1 {
		t.Fatalf("since start: %v", p)
	}
	// a counter reset (restart) counts the new values as the increase
	if d := delta(map[string]float64{"a": 10}, map[string]float64{"a": 3}); d["a"] != 3 {
		t.Fatal(d)
	}
}

const diagBefore = `
http_server_requests_total{method="GET",route="/orders",status="200"} 1000
http_server_requests_total{method="GET",route="/orders",status="500"} 0
http_server_requests_total{method="POST",route="/login",status="200"} 100
http_server_requests_total{method="POST",route="/login",status="429"} 0
http_server_request_duration_seconds_bucket{method="GET",route="/orders",status="200",le="0.1"} 1000
http_server_request_duration_seconds_bucket{method="GET",route="/orders",status="200",le="1"} 1000
http_server_request_duration_seconds_bucket{method="GET",route="/orders",status="200",le="+Inf"} 1000
db_pool_max_open_connections{driver="postgres"} 10
db_pool_in_use_connections{driver="postgres"} 4
db_pool_wait_total{driver="postgres"} 0
db_pool_wait_seconds_total{driver="postgres"} 0
db_query_duration_seconds_bucket{driver="postgres",query="ListOrders",le="0.1"} 10
db_query_duration_seconds_bucket{driver="postgres",query="ListOrders",le="1"} 10
db_query_duration_seconds_bucket{driver="postgres",query="ListOrders",le="+Inf"} 10
db_query_duration_seconds_count{driver="postgres",query="ListOrders"} 10
db_query_errors_total{driver="postgres",query="ListOrders"} 0
jobs_queue_depth{state="pending"} 10
jobs_queue_depth{state="dead"} 0
messaging_consumer_lag{topic="orders",group="billing"} 5
messaging_consumed_total{topic="orders",group="billing",outcome="dead"} 0
go_goroutines 100
`

const diagAfter = `
http_server_requests_total{method="GET",route="/orders",status="200"} 1090
http_server_requests_total{method="GET",route="/orders",status="500"} 10
http_server_requests_total{method="POST",route="/login",status="200"} 120
http_server_requests_total{method="POST",route="/login",status="429"} 10
http_server_request_duration_seconds_bucket{method="GET",route="/orders",status="200",le="0.1"} 1010
http_server_request_duration_seconds_bucket{method="GET",route="/orders",status="200",le="1"} 1090
http_server_request_duration_seconds_bucket{method="GET",route="/orders",status="200",le="+Inf"} 1090
db_pool_max_open_connections{driver="postgres"} 10
db_pool_in_use_connections{driver="postgres"} 10
db_pool_wait_total{driver="postgres"} 40
db_pool_wait_seconds_total{driver="postgres"} 20
db_query_duration_seconds_bucket{driver="postgres",query="ListOrders",le="0.1"} 10
db_query_duration_seconds_bucket{driver="postgres",query="ListOrders",le="1"} 40
db_query_duration_seconds_bucket{driver="postgres",query="ListOrders",le="+Inf"} 40
db_query_duration_seconds_count{driver="postgres",query="ListOrders"} 40
db_query_errors_total{driver="postgres",query="ListOrders"} 3
jobs_queue_depth{state="pending"} 400
jobs_queue_depth{state="dead"} 2
messaging_consumer_lag{topic="orders",group="billing"} 900
messaging_consumed_total{topic="orders",group="billing",outcome="dead"} 4
graft_breaker_state{name="payments"} 2
http_client_circuit_open{client="maps",host="maps.example.com"} 1
cache_backend_unavailable 1
outbox_oldest_pending_seconds 900
outbox_pending 37
outbox_parked 2
db_migrations_dirty 1
graft_concurrency_shed_total{name="server"} 7
graft_concurrency_in_flight{name="server"} 64
graft_concurrency_limit{name="server"} 64
go_goroutines 900
`

func has(fs []Finding, sev, area, substr string) bool {
	for _, f := range fs {
		if f.Severity == sev && f.Area == area && strings.Contains(f.Title+" "+f.Evidence+" "+f.Suggestion, substr) {
			return true
		}
	}
	return false
}

func TestDiagnoseRules(t *testing.T) {
	in := diagInput{old: snap(t, diagBefore), cur: snap(t, diagAfter), window: 30 * time.Second, slow: 250 * time.Millisecond,
		ready:   &readiness{Status: "DOWN", Components: map[string]readyComponent{"db": {Status: "DOWN", Error: "timeout"}, "cache": {Status: "UP"}}},
		queries: []diagSpan{{Query: "SELECT *  FROM orders\n WHERE x = $1", DurationMs: 900}, {Query: "SELECT 1", DurationMs: 2}}}
	fs := diagnose(in)
	for _, c := range []struct{ sev, area, substr string }{
		{"critical", "health", "readiness check db is DOWN"},
		{"critical", "database", "dirty"},
		{"critical", "http", "GET /orders fails 10.0% of requests"},
		{"warning", "http", "POST /login rate-limits"},
		{"warning", "http", "GET /orders is slow: p95"},
		{"critical", "saturation", "concurrency limit server shed 7"},
		{"critical", "database", "database.max_open_conns (now 10)"},
		{"warning", "queries", "named query ListOrders is slow"},
		{"critical", "queries", "named query ListOrders fails 10.0%"},
		{"info", "queries", "slow SQL: SELECT * FROM orders WHERE x = $1"},
		{"warning", "jobs", "the job queue is growing: 400 pending (+390)"},
		{"warning", "jobs", "2 job(s) went dead"},
		{"warning", "messaging", "consumer orders billing is behind by 900"},
		{"warning", "messaging", "dead-lettered 4"},
		{"critical", "outbox", "oldest message waiting 15m0s"},
		{"warning", "outbox", "2 outbox message(s) parked"},
		{"critical", "resilience", "circuit breaker payments is open"},
		{"critical", "upstream", "maps maps.example.com is open"},
		{"critical", "cache", "skipped"},
		{"warning", "runtime", "goroutines grew from 100 to 900"},
	} {
		if !has(fs, c.sev, c.area, c.substr) {
			t.Errorf("missing %s %s %q", c.sev, c.area, c.substr)
		}
	}
	if t.Failed() {
		for _, f := range fs {
			t.Logf("%+v", f)
		}
	}
	for i := 1; i < len(fs); i++ {
		if severityRank(fs[i-1].Severity) > severityRank(fs[i].Severity) {
			t.Fatal("findings are ranked by severity")
		}
	}
	// A quiet window reports nothing but the lack of traffic.
	quiet := diagnose(diagInput{old: snap(t, diagBefore), cur: snap(t, diagBefore), window: time.Second, slow: time.Second})
	if len(quiet) != 1 || !has(quiet, "info", "diagnose", "little traffic") {
		t.Fatalf("quiet: %+v", quiet)
	}
}

// The command against a fake instance: two readings, the token as a header,
// --json, and --fail-on.
func TestDiagnoseCommand(t *testing.T) {
	var reads atomic.Int32
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/readyz":
			_, _ = w.Write([]byte(`{"status":"UP"}`))
		case "/_graft/info":
			_, _ = w.Write([]byte(`{"status":"success","data":{"app":{"name":"orders","version":"1.2.0","profile":"prod"},"uptime_seconds":3600}}`))
		case "/metrics":
			if reads.Add(1) == 1 {
				_, _ = w.Write([]byte(diagBefore))
			} else {
				_, _ = w.Write([]byte(diagAfter))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("GRAFT_ACTUATOR_TOKEN", "s3cret")
	out, err := stdio(t, "", func() error {
		return cmdDiagnose([]string{"--url", srv.URL, "--window", "10ms", "--json"})
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var res struct {
		App      string    `json:"app"`
		Findings []Finding `json:"findings"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(res.App, "orders 1.2.0") || !has(res.Findings, "critical", "database", "max_open_conns") || auth.Load() != "Bearer s3cret" {
		t.Fatalf("%+v auth=%v", res, auth.Load())
	}
	reads.Store(0)
	out, err = stdio(t, "", func() error {
		return cmdDiagnose([]string{"--url", srv.URL, "--window", "10ms", "--fail-on", "critical"})
	})
	if err == nil || !strings.Contains(out, "CRITICAL") || strings.Contains(out, "s3cret") {
		t.Fatalf("--fail-on critical: %v\n%s", err, out)
	}
	for _, bad := range [][]string{{"--url", "ftp://x"}, {"--window", "2h"}, {"--slow", "0s"}, {"--fail-on", "info"}, {"extra"}} {
		if _, err := stdio(t, "", func() error { return cmdDiagnose(bad) }); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// The token is never sent in clear text off this machine, never follows a
// redirect, and what the target sends cannot drive the terminal.
func TestDiagnoseProtectsTheTokenAndTheTerminal(t *testing.T) {
	t.Setenv("GRAFT_ACTUATOR_TOKEN", "s3cret")
	_, err := stdio(t, "", func() error { return cmdDiagnose([]string{"--url", "http://orders.internal:9090", "--window", "0"}) })
	if err == nil || !strings.Contains(err.Error(), "clear text") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("plain http to another host: %v", err)
	}

	var leaked atomic.Value
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Store(r.Header.Get("Authorization"))
	}))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			_, _ = w.Write([]byte(`{"status":"UP"}`))
			return
		}
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	if _, err := stdio(t, "", func() error { return cmdDiagnose([]string{"--url", srv.URL, "--window", "0"}) }); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("a redirect is not followed: %v", err)
	}
	if v, _ := leaked.Load().(string); v != "" {
		t.Fatalf("the token reached another server: %q", v)
	}

	var b strings.Builder
	printFindings(&b, "x", "app\x1b]0;pwned\x07", 0, []Finding{{Severity: "info", Area: "http", Title: "GET /a\x1b[2J\r\nfake line", Evidence: "\u009b31m \x9b"}})
	if strings.ContainsAny(b.String(), "\x1b\x07\r\u009b") || strings.Contains(b.String(), "\nfake line") {
		t.Fatalf("control characters reach the terminal: %q", b.String())
	}
}
