package resilience

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

// work completes n units of work, each taking rtt on the fake clock, with up to
// concurrency of them in flight at once.
func work(l *AdaptiveLimiter, clk *fakeClock, n, concurrency int, rtt time.Duration, dropped bool) {
	for done := 0; done < n; {
		var toks []*Token
		for range concurrency {
			if tok, ok := l.Acquire(); ok {
				toks = append(toks, tok)
			}
		}
		clk.Advance(rtt)
		for _, tok := range toks {
			tok.Release(dropped)
			done++
		}
		if len(toks) == 0 {
			return
		}
	}
}

func TestAdaptiveLimiterRejectsAboveTheLimitAndCountsInFlight(t *testing.T) {
	l := NewAdaptiveLimiter(AdaptiveConfig{Algorithm: Fixed, Initial: 3})
	var toks []*Token
	for range 3 {
		tok, ok := l.Acquire()
		if !ok {
			t.Fatal("under the limit")
		}
		toks = append(toks, tok)
	}
	if _, ok := l.Acquire(); ok || l.Rejected() != 1 || l.InFlight() != 3 {
		t.Fatalf("at the limit: rejected=%d inflight=%d", l.Rejected(), l.InFlight())
	}
	toks[0].Release(false)
	toks[0].Release(false) // twice is harmless
	if l.InFlight() != 2 {
		t.Fatalf("a token releases once: %d", l.InFlight())
	}
	if _, ok := l.Acquire(); !ok {
		t.Fatal("a released slot is reusable")
	}
	work(l, newClock(), 200, 2, time.Millisecond, true)
	if l.Limit() != 3 {
		t.Fatalf("Fixed never moves: %d", l.Limit())
	}
}

func TestAIMDGrowsWhileUsedAndBacksOffOnDrops(t *testing.T) {
	clk := newClock()
	l := NewAdaptiveLimiter(AdaptiveConfig{Algorithm: AIMD, Initial: 10, Min: 2, Max: 40, Window: 10, Backoff: 0.5, Clock: clk.Now})
	work(l, clk, 100, 10, time.Millisecond, false) // saturating the limit with healthy calls
	grown := l.Limit()
	if grown <= 10 {
		t.Fatalf("a limit that is in use and healthy grows: %d", grown)
	}
	work(l, clk, 1000, grown, time.Millisecond, false)
	if l.Limit() != 40 {
		t.Fatalf("growth stops at Max: %d", l.Limit())
	}
	work(l, clk, 20, 5, time.Millisecond, true) // drops
	if l.Limit() >= 40 || l.Limit() < 2 {
		t.Fatalf("drops shrink the limit: %d", l.Limit())
	}
	for range 30 {
		work(l, clk, 20, 2, time.Millisecond, true)
	}
	if l.Limit() != 2 {
		t.Fatalf("the limit never goes below Min: %d", l.Limit())
	}
	idle := NewAdaptiveLimiter(AdaptiveConfig{Algorithm: AIMD, Initial: 100, Window: 10, Clock: clk.Now})
	work(idle, clk, 200, 1, time.Millisecond, false) // barely any concurrency
	if idle.Limit() != 100 {
		t.Fatalf("an unused limit is not inflated: %d", idle.Limit())
	}
}

func TestGradientShrinksWhenLatencyRisesAndRecovers(t *testing.T) {
	clk := newClock()
	l := NewAdaptiveLimiter(AdaptiveConfig{Initial: 50, Min: 5, Max: 200, Window: 10, Clock: clk.Now})
	// Steady 10ms latency with the limit in use: the limit does not collapse.
	for range 30 {
		work(l, clk, 10, l.Limit(), 10*time.Millisecond, false)
	}
	steady := l.Limit()
	if steady < 40 {
		t.Fatalf("steady latency must not shrink the limit: %d", steady)
	}
	// Latency jumps 10x: a queue is building, the limit must come down.
	// (If it lasted for long enough, the new latency would become the norm and the
	// limit would settle: the signal is the rise, so look at how far it falls.)
	degraded := steady
	for range 6 {
		work(l, clk, 10, l.Limit(), 100*time.Millisecond, false)
		degraded = min(degraded, l.Limit())
	}
	if degraded >= steady/2 {
		t.Fatalf("a 10x latency rise must cut the limit sharply: %d -> %d", steady, degraded)
	}
	// Back to normal: it climbs again.
	low := l.Limit()
	for range 200 {
		work(l, clk, 10, l.Limit(), 10*time.Millisecond, false)
	}
	if l.Limit() <= low || l.Limit() <= degraded {
		t.Fatalf("it recovers when latency does: %d -> %d", low, l.Limit())
	}
}

func TestAdaptiveConfigIsSanitised(t *testing.T) {
	l := NewAdaptiveLimiter(AdaptiveConfig{Initial: 5000, Min: 10, Max: 100, Backoff: 5, Tolerance: 0.1})
	if l.Limit() != 100 {
		t.Fatalf("initial is clamped into [Min, Max]: %d", l.Limit())
	}
	if NewAdaptiveLimiter(AdaptiveConfig{Min: 50, Max: 10}).Limit() < 10 {
		t.Fatal("Max below Min is raised")
	}
}

// ---- registry and module

func TestRegistrySharesComponentsByNameAndReportsMetrics(t *testing.T) {
	reg := NewRegistry(slog.New(slog.NewTextHandler(io.Discard, nil)))
	a := reg.Breaker(BreakerConfig{Name: "users", Failures: 1})
	if a != reg.Breaker(BreakerConfig{Name: "users", Failures: 99}) {
		t.Fatal("one breaker per name")
	}
	call(a, false)
	reg.Bulkhead(BulkheadConfig{Name: "bh", MaxConcurrent: 2})
	reg.Limiter("rl", 10, 5).Allow()
	reg.Adaptive(AdaptiveConfig{Name: "http", Initial: 7})

	got := map[string]float64{}
	for _, m := range reg.Metrics() {
		got[m.Name+"/"+m.Labels["name"]] = m.Value
	}
	for k, want := range map[string]float64{
		"graft_breaker_state/users": 2, "graft_breaker_opened_total/users": 1,
		"graft_bulkhead_in_flight/bh": 0, "graft_ratelimit_allowed_total/rl": 1,
		"graft_concurrency_limit/http": 7, "graft_concurrency_shed_total/http": 0,
	} {
		if v, ok := got[k]; !ok || v != want {
			t.Errorf("%s = %v (present %v), want %v", k, v, ok, want)
		}
	}
	var _ graft.MetricsSource = reg
}
