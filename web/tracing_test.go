package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/tracetest"
)

func tracedRouter() *Router {
	r := NewRouter()
	r.Use(RequestID(), Tracing(), Recover(quietLog))
	Get(r, "/users/{id}", Endpoint[helloReq2Path, Empty]{Run: func(ctx context.Context, _ helloReq2Path) (Empty, error) {
		_, sp := graft.StartSpan(ctx, graft.SpanClient, "SELECT")
		sp.End(nil)
		return Empty{}, nil
	}})
	Get(r, "/boom", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) { panic("x") }})
	Get(r, "/err", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) { return Empty{}, errors.New("db down") }})
	return r
}

type helloReq2Path struct{ ID Path[string] }

func TestRequestsBecomeServerSpansNamedByRoute(t *testing.T) {
	rec := tracetest.Install(t)
	r := tracedRouter()
	for _, p := range []string{"/users/1", "/users/2", "/nope"} {
		do(r, "GET", p, "")
	}
	spans := rec.Spans()
	var names []string
	for _, s := range spans {
		if s.Kind == graft.SpanServer {
			names = append(names, s.Name)
		}
	}
	if strings.Join(names, "|") != "GET /users/{id}|GET /users/{id}|GET unmatched" {
		t.Fatalf("span names use the route pattern, so they stay low-cardinality: %v", names)
	}
	s := spans[0]
	if s.Attrs["http.route"] != "/users/{id}" || s.Attrs["http.response.status_code"] != 200 || s.Attrs["http.request.method"] != "GET" || s.Err != nil || !s.Ended {
		t.Fatalf("%+v", s)
	}
	db, _ := rec.Find("SELECT")
	if db.ParentID != s.SpanID || db.TraceID != s.TraceID {
		t.Fatalf("spans started in a handler are children of the request span: %+v", db)
	}
}

func TestServerErrorsAndPanicsMarkTheSpanFailed(t *testing.T) {
	rec := tracetest.Install(t)
	r := tracedRouter()
	do(r, "GET", "/boom", "")
	do(r, "GET", "/err", "")
	for _, route := range []string{"GET /boom", "GET /err"} {
		s, ok := rec.Find(route)
		if !ok || s.Err == nil || s.Attrs["http.response.status_code"] != 500 {
			t.Fatalf("%s: a 5xx must fail the span: %+v", route, s)
		}
	}
}

func TestIncomingTraceparentContinuesTheTrace(t *testing.T) {
	rec := tracetest.Install(t)
	r := tracedRouter()
	do(r, "GET", "/users/1", "", "Traceparent", "upstream-trace/upstream-span")
	s := rec.Spans()[0]
	if s.TraceID != "upstream-trace" || s.ParentID != "upstream-span" {
		t.Fatalf("a request carrying traceparent joins the caller's trace: %+v", s)
	}
}

func TestTraceIDReachesLogsAndProblemResponses(t *testing.T) {
	rec := tracetest.Install(t)
	r := NewRouter()
	r.Use(RequestID(), Tracing())
	Get(r, "/fail", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) {
		return Empty{}, errors.New("boom")
	}})
	w := do(r, "GET", "/fail", "")
	p := problem(t, w)
	if want := rec.Spans()[0].TraceID; p.TraceID != want || want == "" {
		t.Fatalf("error responses carry the trace id so a user report leads straight to the trace: %q want %q", p.TraceID, want)
	}
}

func TestTracingCostsNothingWhenOff(t *testing.T) {
	graft.SetTracer(nil)
	h := Tracing()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	req := httptest.NewRequest("GET", "/x", nil)
	w := &nopWriter{h: http.Header{}}
	if n := testing.AllocsPerRun(200, func() { h.ServeHTTP(w, req) }); n > 0 {
		t.Fatalf("the disabled middleware must not allocate, got %v", n)
	}
}

func TestProbesAreNotTraced(t *testing.T) {
	rec := tracetest.Install(t)
	r := NewRouter()
	r.Use(Tracing())
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		Get(r, p, Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
		do(r, "GET", p, "")
	}
	Get(r, "/api", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	do(r, "GET", "/api", "")
	if spans := rec.Spans(); len(spans) != 1 || spans[0].Name != "GET /api" {
		t.Fatalf("only the real request is traced, not orchestrator probes: %+v", spans)
	}
}

// The default router's fused step behaves as RequestID followed by Tracing,
// with one request copy fewer when the request is traced.
func TestFusedRequestIDAndTracing(t *testing.T) {
	rec := tracetest.Install(t)
	var seenID string
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenID = graft.RequestID(r.Context())
		if graft.TraceID(r.Context()) == "" {
			t.Error("the handler runs inside the span")
		}
	})
	fused := requestIDAndTracing()(final)
	separate := RequestID()(Tracing()(final))
	for name, h := range map[string]http.Handler{"fused": fused, "separate": separate} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("X-Request-Id", "abc123")
		h.ServeHTTP(w, req)
		if w.Header().Get("X-Request-Id") != "abc123" || seenID != "abc123" {
			t.Fatalf("%s: header %q, id in the handler %q", name, w.Header().Get("X-Request-Id"), seenID)
		}
	}
	if n := len(rec.Spans()); n != 2 {
		t.Fatalf("one span per request, got %d", n)
	}
	allocs := func(h http.Handler) float64 {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		w := httptest.NewRecorder()
		return testing.AllocsPerRun(200, func() { h.ServeHTTP(w, req) })
	}
	f, s := allocs(fused), allocs(separate)
	t.Logf("traced request: %v allocations fused, %v separate", f, s)
	if f > s-1 {
		t.Fatalf("the fused step must save the second request copy: %v vs %v", f, s)
	}
}
