package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

// downStore is a backend that can be taken down: while down every call waits
// (as a dial or read timeout would) and fails.
type downStore struct {
	*MemoryStore
	down  atomic.Bool
	delay time.Duration
	calls atomic.Int32
}

var errDown = errors.New("dial tcp 10.0.0.1:6379: i/o timeout")

func (s *downStore) fail(ctx context.Context) error {
	s.calls.Add(1)
	if !s.down.Load() {
		return nil
	}
	select {
	case <-time.After(s.delay):
		return errDown
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *downStore) Get(ctx context.Context, k string) ([]byte, bool, error) {
	if err := s.fail(ctx); err != nil {
		return nil, false, err
	}
	return s.MemoryStore.Get(ctx, k)
}

func (s *downStore) Set(ctx context.Context, k string, v []byte, ttl time.Duration) error {
	if err := s.fail(ctx); err != nil {
		return err
	}
	return s.MemoryStore.Set(ctx, k, v, ttl)
}

func (s *downStore) Delete(ctx context.Context, k string) error {
	if err := s.fail(ctx); err != nil {
		return err
	}
	return s.MemoryStore.Delete(ctx, k)
}

func guardedFor(s Store, failures int) (*guarded, *clock) {
	c := newClock()
	g := guard(s, "default", failures, time.Minute, quiet).(*guarded)
	g.now = c.now
	return g, c
}

func TestBreakerSkipsABackendThatKeepsFailing(t *testing.T) {
	s := &downStore{MemoryStore: NewMemoryStore(), delay: 30 * time.Millisecond}
	s.down.Store(true)
	g, clk := guardedFor(s, 3)
	for i := range 3 {
		if _, _, err := g.Get(ctx, "k"); !errors.Is(err, errDown) {
			t.Fatalf("call %d reaches the backend and fails with its error: %v", i, err)
		}
	}
	start := time.Now()
	for range 100 {
		if _, _, err := g.Get(ctx, "k"); !errors.Is(err, ErrBackendUnavailable) {
			t.Fatalf("after 3 failures the backend is skipped: %v", err)
		}
	}
	if took := time.Since(start); took > 20*time.Millisecond {
		t.Fatalf("skipped calls must not wait for the backend: 100 took %v", took)
	}
	if n := s.calls.Load(); n != 3 {
		t.Fatalf("skipped calls never reach the backend: %d calls", n)
	}
	if err := g.Set(ctx, "k", []byte("v"), 0); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("writes are skipped too: %v", err)
	}

	// Still down at the end of the cooldown: one probe, then skipped again.
	clk.advance(time.Minute)
	if _, _, err := g.Get(ctx, "k"); !errors.Is(err, errDown) {
		t.Fatalf("after the cooldown one call probes the backend: %v", err)
	}
	if _, _, err := g.Get(ctx, "k"); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("a failed probe skips the backend for another cooldown: %v", err)
	}

	// Back up: the probe succeeds and every call goes through again.
	s.down.Store(false)
	clk.advance(time.Minute)
	for range 5 {
		if _, _, err := g.Get(ctx, "k"); err != nil {
			t.Fatalf("a successful probe closes the breaker: %v", err)
		}
	}
	m := metricsByName(g.Metrics())
	if m["cache_backend_unavailable"] != 0 || m["cache_backend_trips_total"] != 1 || m["cache_backend_skipped_total"] != 102 {
		t.Fatalf("metrics: %v", m)
	}
}

func TestBreakerSendsOneProbeAtATime(t *testing.T) {
	s := &downStore{MemoryStore: NewMemoryStore(), delay: 100 * time.Millisecond}
	s.down.Store(true)
	g, clk := guardedFor(s, 1)
	_, _, _ = g.Get(ctx, "k") // trips it
	clk.advance(time.Minute)
	before := s.calls.Load()
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _, _ = g.Get(ctx, "k") }()
	}
	wg.Wait()
	if n := s.calls.Load() - before; n != 1 {
		t.Fatalf("while a probe is out the other calls are skipped: %d reached the backend", n)
	}
}

func TestBreakerIgnoresTheCallersOwnCancellation(t *testing.T) {
	s := &downStore{MemoryStore: NewMemoryStore(), delay: time.Second}
	s.down.Store(true)
	g, _ := guardedFor(s, 2)
	for range 5 {
		cctx, cancel := context.WithTimeout(ctx, time.Millisecond)
		_, _, _ = g.Get(cctx, "k")
		cancel()
	}
	if m := metricsByName(g.Metrics()); m["cache_backend_trips_total"] != 0 {
		t.Fatalf("a caller that gave up says nothing about the backend: %v", m)
	}
}

// Through the Manager: with the default fail_open policy a Redis outage costs
// a few slow calls, then requests go straight to the loader. Readiness still
// sees the real backend.
func TestManagerSkipsADownBackend(t *testing.T) {
	s := &downStore{MemoryStore: NewMemoryStore(), delay: 50 * time.Millisecond}
	m, _ := mgr(t, map[string]any{"cache": map[string]any{"driver": "slow", "breaker_failures": 2}},
		WithDriver(StoreDriver("slow", func(context.Context, OpenInput) (Store, error) { return s, nil })))
	c, err := Typed[int, muser](m, "users")
	if err != nil {
		t.Fatal(err)
	}
	s.down.Store(true)
	var loads atomic.Int32
	load := func(context.Context) (muser, error) { loads.Add(1); return muser{ID: 1}, nil }
	for range 2 { // each: a failed read, then a failed write-back
		if _, err := c.GetOrLoad(ctx, 1, load); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	for range 50 {
		if u, err := c.GetOrLoad(ctx, 1, load); err != nil || u.ID != 1 {
			t.Fatalf("fail_open serves from the loader: %v %v", u, err)
		}
	}
	if took := time.Since(start); took > 25*time.Millisecond {
		t.Fatalf("with the backend skipped, requests do not wait for it: 50 took %v", took)
	}
	if loads.Load() != 52 {
		t.Fatalf("every request is served by the loader: %d", loads.Load())
	}
	var open bool
	for _, sm := range m.Metrics() {
		if sm.Name == "cache_backend_unavailable" && sm.Labels["instance"] == DefaultInstance && sm.Value == 1 {
			open = true
		}
	}
	if !open {
		t.Fatalf("the breaker reports itself: %v", m.Metrics())
	}

	m2, _ := mgr(t, map[string]any{"cache": map[string]any{"driver": "slow", "breaker_failures": 0}},
		WithDriver(StoreDriver("slow", func(context.Context, OpenInput) (Store, error) { return s, nil })))
	if _, ok := m2.inst[DefaultInstance].store.(*guarded); ok {
		t.Fatal("breaker_failures: 0 turns the breaker off")
	}
}

func metricsByName(ms []graft.MetricSample) map[string]float64 {
	out := map[string]float64{}
	for _, m := range ms {
		out[m.Name] = m.Value
	}
	return out
}
