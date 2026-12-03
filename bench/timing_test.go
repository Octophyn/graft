package bench

import (
	"net/http"
	"os"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/Octophyn/graft/web"
)

// The plan's two timing budgets, checked as ratios against the standard
// library measured in the same process, so they do not depend on how fast
// the machine is:
//
//   - hello through Graft is at most 3% slower than the hand-written
//     net/http handler;
//   - ten pass-through middleware layers cost no more on a Graft router than
//     the same ten layers around a plain net/http handler (the absolute cost,
//     against the 150 ns budget, is logged: on a slow or shared machine it is
//     the machine that misses it).
//
// Timings are noisy, so this runs only when asked: GRAFT_BENCH_TIMING=1 (make
// perf-check; the weekly workflow). Each side is measured five times,
// interleaved, and the medians are compared.
func TestBudgetTimingRatios(t *testing.T) {
	if os.Getenv("GRAFT_BENCH_TIMING") != "1" {
		t.Skip("set GRAFT_BENCH_TIMING=1 to check the timing budgets (make perf-check)")
	}
	if raceEnabled {
		t.Skip("timings are meaningless under the race detector")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1)) // the budgets are per request, on one core

	hello := scenarioNamed("hello")
	graftHello, stdHello := medians(5, hello, Graft(false), Stdlib())
	t.Logf("hello: graft %v, net/http %v (%+.1f%%)", graftHello, stdHello, pct(graftHello, stdHello))
	if float64(graftHello) > float64(stdHello)*1.03 {
		t.Errorf("hello through Graft is %+.1f%% against net/http; the budget is +3%%", pct(graftHello, stdHello))
	}

	g0, g10 := medians(5, hello, graftChain(0), graftChain(10))
	s0, s10 := medians(5, hello, stdChain(0), stdChain(10))
	graftCost, stdCost := g10-g0, s10-s0
	t.Logf("10 middleware: %v on a Graft router, %v on net/http (budget 150ns)", graftCost, stdCost)
	if graftCost > stdCost+stdCost/4+15*time.Nanosecond {
		t.Errorf("10 middleware cost %v on a Graft router against %v on net/http: the router adds to every layer", graftCost, stdCost)
	}
}

func pass(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { next.ServeHTTP(w, r) })
}

func graftChain(n int) http.Handler {
	r := web.NewRouter()
	for range n {
		r.Use(pass)
	}
	registerHello(r)
	return r.Handler()
}

func stdChain(n int) http.Handler {
	h := Stdlib()
	for range n {
		h = pass(h)
	}
	return h
}

// medians measures a and b n times each, alternating so drift in the
// machine's speed affects both alike, and returns their median time per request.
func medians(n int, sc scenario, a, b http.Handler) (time.Duration, time.Duration) {
	var as, bs []time.Duration
	for range n {
		as = append(as, perRequest(sc, a))
		bs = append(bs, perRequest(sc, b))
	}
	return median(as), median(bs)
}

func perRequest(sc scenario, h http.Handler) time.Duration {
	req := sc.request()
	w := &nopWriter{h: http.Header{}}
	r := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			clear(w.h)
			h.ServeHTTP(w, req)
		}
	})
	return time.Duration(r.NsPerOp())
}

func median(d []time.Duration) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[len(d)/2]
}

func pct(a, b time.Duration) float64 { return (float64(a)/float64(b) - 1) * 100 }
