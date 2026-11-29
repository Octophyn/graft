package bench

import (
	"bytes"
	"context"
	"fmt"
	"github.com/Octophyn/graft"
	"net/http"
	"testing"

	"github.com/Octophyn/graft/web"
)

// Allocation budgets. Allocation counts are deterministic (unlike timings), so
// they can gate CI. Each budget is the measured value plus a little headroom; a
// failure means a change made the hot path allocate more and should be looked at,
// not that the budget must be raised.

func allocs(h http.Handler, sc scenario) float64 {
	req := sc.request()
	var body *rewind
	if sc.body != "" {
		body = &rewind{b: []byte(sc.body), r: bytes.NewReader(nil)}
		req.Body, req.ContentLength = body, int64(len(sc.body))
	}
	w := &nopWriter{h: http.Header{}}
	return testing.AllocsPerRun(200, func() {
		if body != nil {
			body.reset()
		}
		clear(w.h)
		h.ServeHTTP(w, req)
	})
}

func scenarioNamed(name string) scenario {
	for _, s := range scenarios {
		if s.name == name {
			return s
		}
	}
	panic(name)
}

// Plan §13: a hello endpoint allocates within one of the hand-written handler.
func TestBudgetHelloVsStdlib(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	sc := scenarioNamed("hello")
	g, s := allocs(Graft(false), sc), allocs(Stdlib(), sc)
	t.Logf("hello: graft %v allocs, stdlib %v", g, s)
	if g > s+1 {
		t.Fatalf("graft hello allocates %v, stdlib %v: budget is stdlib+1", g, s)
	}
}

func TestBudgetTypedGenerated(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	for name, max := range map[string]float64{"hello": 3, "param": 5, "typed": 7} {
		got := allocs(Graft(false), scenarioNamed(name))
		t.Logf("%s: %v allocs (budget %v)", name, got, max)
		if got > max {
			t.Errorf("%s: %v allocations, budget %v", name, got, max)
		}
	}
}

// Each middleware layer must be (nearly) free: ten pass-through layers add no
// allocations beyond those a layer needs to wrap, and that happens at startup.
func TestBudgetMiddlewareChain(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	pass := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) })
	}
	build := func(n int) http.Handler {
		r := web.NewRouter()
		for i := 0; i < n; i++ {
			r.Use(pass)
		}
		registerHello(r)
		return r.Handler()
	}
	sc := scenarioNamed("hello")
	base, ten := allocs(build(0), sc), allocs(build(10), sc)
	t.Logf("hello: %v allocs with 0 layers, %v with 10", base, ten)
	if ten > base {
		t.Fatalf("10 pass-through middleware add %v allocations per request", ten-base)
	}
}

func registerHello(r *web.Router) {
	web.Get(r, "/hello", web.Endpoint[web.Empty, Greeting]{Name: "hello",
		Run: func(context.Context, web.Empty) (Greeting, error) { return Greeting{"hello"}, nil }})
}

// ---- timing benchmarks for the plan's per-request budgets (not CI-gated: timings are noisy)
//
// go test -run='^$' -bench='MiddlewareChain|SpanNoop' -benchmem -cpu=1 -count=10

func BenchmarkMiddlewareChain(b *testing.B) {
	pass := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) })
	}
	for _, n := range []int{0, 10} {
		b.Run(fmt.Sprintf("layers=%d", n), func(b *testing.B) {
			r := web.NewRouter()
			for i := 0; i < n; i++ {
				r.Use(pass)
			}
			registerHello(r)
			h := r.Handler()
			req := scenarioNamed("hello").request()
			w := &nopWriter{h: http.Header{}}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				clear(w.h)
				h.ServeHTTP(w, req)
			}
		})
	}
}

// An unsampled span: no tracer is installed, so starting and ending one must be free.
func BenchmarkSpanNoop(b *testing.B) {
	graft.SetTracer(nil)
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, s := graft.StartSpan(ctx, graft.SpanServer, "x", graft.StringAttr("a", "b"))
		s.End(nil)
	}
}
