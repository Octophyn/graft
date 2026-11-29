package shed

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/resilience"
	"github.com/Octophyn/graft/web"
)

// ---- HTTP middleware

func serve(t *testing.T, mw web.Middleware, h http.HandlerFunc, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	mw(h).ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestMiddlewareRejectsAtTheLimitWithRetryAfter(t *testing.T) {
	l := resilience.NewAdaptiveLimiter(resilience.AdaptiveConfig{Algorithm: resilience.Fixed, Initial: 2})
	mw := Middleware(l, Options{RetryAfter: 3 * time.Second})
	started, release := make(chan struct{}, 2), make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			serve(t, mw, func(w http.ResponseWriter, r *http.Request) { started <- struct{}{}; <-release }, "/slow")
		}()
	}
	<-started
	<-started
	rec := serve(t, mw, func(http.ResponseWriter, *http.Request) { t.Error("a shed request must not reach the handler") }, "/api/x")
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "3" {
		t.Fatalf("%d retry-after=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	var p web.Envelope[any]
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Code != "OVERLOADED" || p.Status != web.StatusFailure {
		t.Fatalf("%+v %v", p, err)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatal(rec.Header().Get("Content-Type"))
	}
	// Probes and the operations endpoints are never shed, however busy we are.
	for _, path := range []string{"/healthz", "/readyz", "/startupz", "/metrics", "/_graft/routes"} {
		if rec := serve(t, mw, func(w http.ResponseWriter, r *http.Request) {}, path); rec.Code != 200 {
			t.Errorf("%s was shed (%d)", path, rec.Code)
		}
	}
	close(release)
	wg.Wait()
	if rec := serve(t, mw, func(w http.ResponseWriter, r *http.Request) {}, "/api/x"); rec.Code != 200 || l.InFlight() != 0 {
		t.Fatalf("capacity returns when work completes: %d inflight=%d", rec.Code, l.InFlight())
	}
}

func TestMiddlewareCanAnswer429AndTreatsDownstreamOverloadAsADrop(t *testing.T) {
	l := resilience.NewAdaptiveLimiter(resilience.AdaptiveConfig{Algorithm: resilience.AIMD, Initial: 20, Window: 5, Backoff: 0.5})
	mw := Middleware(l, Options{Status: 429})
	for range 10 {
		serve(t, mw, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusGatewayTimeout) }, "/api")
	}
	if l.Limit() >= 20 {
		t.Fatalf("handlers answering 504 are a congestion signal: limit %d", l.Limit())
	}
	full := resilience.NewAdaptiveLimiter(resilience.AdaptiveConfig{Algorithm: resilience.Fixed, Initial: 1})
	tok, _ := full.Acquire()
	defer tok.Release(false)
	if rec := serve(t, Middleware(full, Options{Status: 429}), func(http.ResponseWriter, *http.Request) {}, "/api"); rec.Code != 429 {
		t.Fatal(rec.Code)
	}
}

func TestIsolateGivesAGroupOfRoutesItsOwnConcurrencyBudget(t *testing.T) {
	b := resilience.NewBulkhead(resilience.BulkheadConfig{Name: "reports", MaxConcurrent: 1})
	mw := Isolate(b)
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve(t, mw, func(w http.ResponseWriter, r *http.Request) { close(started); <-release }, "/reports")
	}()
	<-started
	rec := serve(t, mw, func(http.ResponseWriter, *http.Request) {}, "/reports")
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("a full bulkhead answers 503: %d", rec.Code)
	}
	close(release)
	<-done
	if rec := serve(t, mw, func(http.ResponseWriter, *http.Request) {}, "/reports"); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

func TestModuleInstallsSheddingFromConfiguration(t *testing.T) {
	build := func(values map[string]any) (*web.Router, *resilience.Registry) {
		t.Helper()
		var r *web.Router
		var reg *resilience.Registry
		app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			graft.WithConfig(config.FromMap(values)), web.Module(), resilience.Module(), Module(),
			graft.NewModule("probe", graft.Invoke(func(rt *web.Router, rg *resilience.Registry) { r, reg = rt, rg })))
		if err != nil {
			t.Fatal(err)
		}
		_ = app
		return r, reg
	}
	_, reg := build(map[string]any{})
	for _, m := range reg.Metrics() {
		if m.Name == "graft_concurrency_limit" {
			t.Fatal("shedding is off unless enabled")
		}
	}
	r, reg := build(map[string]any{"resilience": map[string]any{"shed": map[string]any{
		"enabled": true, "algorithm": "fixed", "initial_limit": 1, "min_limit": 1, "max_limit": 1, "status": 429}}})
	l := reg.Adaptive(resilience.AdaptiveConfig{Name: "http"})
	if l.Limit() != 1 {
		t.Fatalf("limits come from configuration: %d", l.Limit())
	}
	started, release := make(chan struct{}), make(chan struct{})
	type empty struct{}
	web.Get(r, "/work", web.Endpoint[web.Empty, empty]{Name: "work", Run: func(context.Context, web.Empty) (empty, error) {
		close(started)
		<-release
		return empty{}, nil
	}})
	done := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", "/work", nil))
		done <- rec.Code
	}()
	<-started
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/work", nil))
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("the module's middleware sheds: %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	close(release)
	if code := <-done; code != 200 {
		t.Fatal(code)
	}

	_, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		graft.WithConfig(config.FromMap(map[string]any{"resilience": map[string]any{"shed": map[string]any{"algorithm": "magic"}}})),
		web.Module(), resilience.Module(), Module())
	if err == nil || !strings.Contains(err.Error(), "algorithm") {
		t.Fatalf("an unknown algorithm fails startup naming the key: %v", err)
	}
}
