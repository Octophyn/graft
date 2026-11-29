package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	ctx   = context.Background()
	quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock                   { return &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }
func (c *clock) now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func get[K comparable, V any](t *testing.T, c Cache[K, V], k K) (V, bool) {
	t.Helper()
	v, ok, err := c.Get(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	return v, ok
}

// ---- memory: LRU, TTL

func TestLRUEvictsLeastRecentlyUsed(t *testing.T) {
	m := NewMemory[string, int](nil, "lru", MaxEntries(3), Shards(1), NoExpiry())
	for i, k := range []string{"a", "b", "c"} {
		_ = m.Set(ctx, k, i)
	}
	get(t, Cache[string, int](m), "a") // a is now the most recent; b is the oldest
	_ = m.Set(ctx, "d", 3)
	if _, ok := get(t, Cache[string, int](m), "b"); ok {
		t.Fatal("b was least recently used and must be evicted")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := get(t, Cache[string, int](m), k); !ok {
			t.Fatalf("%s must survive", k)
		}
	}
	if st := m.Stats(); st.Evictions != 1 || st.Entries != 3 {
		t.Fatalf("%+v", st)
	}
}

func TestTTLExpiryAndOverrides(t *testing.T) {
	clk := newClock()
	m := NewMemory[string, int](nil, "ttl", TTL(time.Minute), WithClock(clk.now))
	_ = m.Set(ctx, "default", 1)
	_ = m.Set(ctx, "short", 2, WithTTL(10*time.Second))
	_ = m.Set(ctx, "forever", 3, WithNoExpiry())
	clk.advance(30 * time.Second)
	if _, ok := get(t, Cache[string, int](m), "short"); ok {
		t.Fatal("short TTL has passed")
	}
	if _, ok := get(t, Cache[string, int](m), "default"); !ok {
		t.Fatal("default TTL has not passed")
	}
	clk.advance(time.Hour)
	if _, ok := get(t, Cache[string, int](m), "default"); ok {
		t.Fatal("default TTL has passed")
	}
	if _, ok := get(t, Cache[string, int](m), "forever"); !ok {
		t.Fatal("no-expiry entries stay")
	}
	if st := m.Stats(); st.Expirations != 2 {
		t.Fatalf("%+v", st)
	}
}

func TestSweepRemovesExpiredUnreadEntries(t *testing.T) {
	clk := newClock()
	m := NewMemory[int, int](nil, "sweep", TTL(time.Second), WithClock(clk.now))
	for i := range 100 {
		_ = m.Set(ctx, i, i)
	}
	clk.advance(time.Minute)
	if m.Len() != 100 {
		t.Fatal("expiry is lazy until swept")
	}
	m.sweep()
	if m.Len() != 0 || m.Stats().Expirations != 100 {
		t.Fatalf("%d %+v", m.Len(), m.Stats())
	}
}

func TestJitterStaysWithinBounds(t *testing.T) {
	o := options{ttl: time.Minute, jitter: 0.2}
	now := newClock().now()
	lo, hi := time.Hour, time.Duration(0)
	for range 2000 {
		d := o.expiry(callOptions{}, now, rand.Float64).Sub(now)
		lo, hi = min(lo, d), max(hi, d)
	}
	if lo < 48*time.Second || hi > 72*time.Second || hi-lo < 10*time.Second {
		t.Fatalf("±20%% of a minute, and actually spread: got %v..%v", lo, hi)
	}
}

func TestUpdateKeepsSingleEntry(t *testing.T) {
	m := NewMemory[string, int](nil, "u", NoExpiry())
	_ = m.Set(ctx, "k", 1)
	_ = m.Set(ctx, "k", 2)
	if v, _ := get(t, Cache[string, int](m), "k"); v != 2 || m.Len() != 1 {
		t.Fatalf("%d %d", v, m.Len())
	}
	_ = m.Delete(ctx, "k")
	if _, ok := get(t, Cache[string, int](m), "k"); ok || m.Len() != 0 {
		t.Fatal("deleted")
	}
}

// ---- stampede protection

func TestConcurrentMissesShareOneLoad(t *testing.T) {
	m := NewMemory[string, int](nil, "sf")
	var loads atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]int, 50)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := m.GetOrLoad(ctx, "k", func(context.Context) (int, error) {
				loads.Add(1)
				<-release
				return 42, nil
			})
			if err != nil {
				t.Error(err)
			}
			results[i] = v
		}()
	}
	time.Sleep(50 * time.Millisecond) // let everyone pile up behind the single load
	close(release)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("the loader must run once for 50 concurrent callers, ran %d times", loads.Load())
	}
	for _, v := range results {
		if v != 42 {
			t.Fatal("every caller gets the loaded value")
		}
	}
	if _, ok := get(t, Cache[string, int](m), "k"); !ok {
		t.Fatal("and it is cached afterwards")
	}
	if st := m.Stats(); st.Loads != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestLoadErrorsAreSharedButNotCached(t *testing.T) {
	m := NewMemory[string, int](nil, "err")
	boom := errors.New("db down")
	calls := 0
	load := func(context.Context) (int, error) { calls++; return 0, boom }
	if _, err := m.GetOrLoad(ctx, "k", load); !errors.Is(err, boom) {
		t.Fatalf("%v", err)
	}
	if _, err := m.GetOrLoad(ctx, "k", load); !errors.Is(err, boom) || calls != 2 {
		t.Fatalf("a failure must not be cached: calls=%d err=%v", calls, err)
	}
	if v, err := m.GetOrLoad(ctx, "k", func(context.Context) (int, error) { return 7, nil }); err != nil || v != 7 {
		t.Fatalf("recovers after the dependency does: %v %v", v, err)
	}
	if st := m.Stats(); st.LoadErrors != 2 || st.Loads != 3 {
		t.Fatalf("%+v", st)
	}
}

func TestCallerCancellationDoesNotFailOthers(t *testing.T) {
	m := NewMemory[string, int](nil, "cancel")
	release := make(chan struct{})
	started := make(chan struct{})
	load := func(lctx context.Context) (int, error) {
		close(started)
		select {
		case <-release:
			return 9, nil
		case <-lctx.Done():
			return 0, lctx.Err() // would fire if the loader were tied to the first caller's context
		}
	}
	leaderCtx, cancelLeader := context.WithCancel(ctx)
	leaderErr := make(chan error, 1)
	go func() { _, err := m.GetOrLoad(leaderCtx, "k", load); leaderErr <- err }()
	<-started

	waiterDone := make(chan int, 1)
	go func() {
		v, err := m.GetOrLoad(ctx, "k", func(context.Context) (int, error) { t.Error("second loader must not run"); return 0, nil })
		if err != nil {
			t.Error(err)
		}
		waiterDone <- v
	}()
	time.Sleep(30 * time.Millisecond)
	cancelLeader() // the caller that started the load gives up
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("the impatient caller gets its own cancellation: %v", err)
	}
	close(release)
	if v := <-waiterDone; v != 9 {
		t.Fatalf("the waiting caller must still get the value, got %d", v)
	}
}

func TestLoaderPanicBecomesError(t *testing.T) {
	m := NewMemory[string, int](nil, "panic")
	_, err := m.GetOrLoad(ctx, "k", func(context.Context) (int, error) { panic("bug") })
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("%v", err)
	}
	if v, err := m.GetOrLoad(ctx, "k", func(context.Context) (int, error) { return 1, nil }); err != nil || v != 1 {
		t.Fatal("the key must not be stuck after a panic")
	}
}

func TestLoadTimeout(t *testing.T) {
	m := NewMemory[string, int](nil, "timeout", LoadTimeout(30*time.Millisecond))
	_, err := m.GetOrLoad(ctx, "k", func(lctx context.Context) (int, error) { <-lctx.Done(); return 0, lctx.Err() })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
}

func TestInvalidationDuringLoadWins(t *testing.T) {
	for name, invalidate := range map[string]func(*Memory[string, int]){
		"Delete": func(m *Memory[string, int]) { _ = m.Delete(ctx, "k") },
		"Set":    func(m *Memory[string, int]) { _ = m.Set(ctx, "k", 100) },
	} {
		t.Run(name, func(t *testing.T) {
			m := NewMemory[string, int](nil, "inv", NoExpiry())
			started, release := make(chan struct{}), make(chan struct{})
			done := make(chan int, 1)
			go func() {
				v, _ := m.GetOrLoad(ctx, "k", func(context.Context) (int, error) { close(started); <-release; return 1, nil })
				done <- v
			}()
			<-started
			invalidate(m) // the underlying data changed while the (now stale) load runs
			close(release)
			if v := <-done; v != 1 {
				t.Fatalf("the caller still receives what it loaded, got %d", v)
			}
			v, ok := get(t, Cache[string, int](m), "k")
			switch name {
			case "Delete":
				if ok {
					t.Fatalf("a stale load must not resurrect a deleted key, found %d", v)
				}
			case "Set":
				if !ok || v != 100 {
					t.Fatalf("the explicit Set must win over the stale load, got %d %v", v, ok)
				}
			}
		})
	}
}

func TestRegistryKillSwitchMakesCachesPassThrough(t *testing.T) {
	r := NewRegistry(Config{Enabled: false, DefaultTTL: time.Minute, MaxEntries: 10, SweepInterval: time.Second})
	m := NewMemory[string, int](r, "off")
	calls := 0
	for range 3 {
		_, _ = m.GetOrLoad(ctx, "k", func(context.Context) (int, error) { calls++; return 1, nil })
	}
	if calls != 3 || m.Len() != 0 {
		t.Fatalf("a disabled cache never stores: calls=%d len=%d", calls, m.Len())
	}
}

func TestWrap(t *testing.T) {
	m := NewMemory[int, string](nil, "wrap")
	calls := 0
	find := Wrap(func(_ context.Context, id int) (string, error) {
		calls++
		if id < 0 {
			return "", errors.New("bad id")
		}
		return fmt.Sprint("user-", id), nil
	}, Cache[int, string](m))
	for range 3 {
		if v, err := find(ctx, 7); err != nil || v != "user-7" {
			t.Fatalf("%v %v", v, err)
		}
	}
	if _, err := find(ctx, -1); err == nil {
		t.Fatal("errors pass through")
	}
	if calls != 2 {
		t.Fatalf("one call for id 7, one for -1: %d", calls)
	}
}

// ---- registry, metrics

func TestRegistryMetricsAndDuplicateNames(t *testing.T) {
	r := NewRegistry(Config{Enabled: true, DefaultTTL: time.Minute, MaxEntries: 10, SweepInterval: time.Second})
	m := NewMemory[string, int](r, "users")
	_, _ = m.GetOrLoad(ctx, "a", func(context.Context) (int, error) { return 1, nil })
	_, _ = m.GetOrLoad(ctx, "a", func(context.Context) (int, error) { return 1, nil })
	got := map[string]float64{}
	for _, s := range r.Metrics() {
		if s.Labels["cache"] == "users" {
			got[s.Name] = s.Value
		}
	}
	if got["cache_hits_total"] != 1 || got["cache_misses_total"] != 1 || got["cache_loads_total"] != 1 || got["cache_entries"] != 1 {
		t.Fatalf("%v", got)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("two caches with one name would silently merge their metrics: must panic at startup")
		}
	}()
	NewMemory[string, int](r, "users")
}

func TestRegistrySweeperRuns(t *testing.T) {
	r := NewRegistry(Config{Enabled: true, DefaultTTL: time.Millisecond, MaxEntries: 100, SweepInterval: 10 * time.Millisecond})
	m := NewMemory[int, int](r, "s")
	for i := range 50 {
		_ = m.Set(ctx, i, i)
	}
	_ = r.Start(ctx)
	defer r.Stop(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for m.Len() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if m.Len() != 0 {
		t.Fatalf("the background sweeper must purge expired entries, %d left", m.Len())
	}
}

// ---- remote and tiered

type flakyStore struct {
	*MemoryStore
	fail    atomic.Bool
	lastTTL atomic.Int64
	gets    atomic.Int32
}

var errStore = errors.New("connection refused")

func (s *flakyStore) Get(c context.Context, k string) ([]byte, bool, error) {
	s.gets.Add(1)
	if s.fail.Load() {
		return nil, false, errStore
	}
	return s.MemoryStore.Get(c, k)
}
func (s *flakyStore) Set(c context.Context, k string, v []byte, ttl time.Duration) error {
	s.lastTTL.Store(int64(ttl))
	if s.fail.Load() {
		return errStore
	}
	return s.MemoryStore.Set(c, k, v, ttl)
}

func newFlaky() *flakyStore { return &flakyStore{MemoryStore: NewMemoryStore()} }

type user struct {
	ID   int
	Name string
}

func remote(st Store, ttl time.Duration) *Remote[int, user] {
	return NewRemote[int, user](nil, "users", st, nil, []RemoteOption[int]{WithLogger[int](quiet)}, TTL(ttl))
}

func TestRemoteRoundTripPrefixAndTTL(t *testing.T) {
	st := newFlaky()
	c := remote(st, time.Minute)
	if err := c.Set(ctx, 7, user{7, "ada"}); err != nil {
		t.Fatal(err)
	}
	if v, ok := get(t, Cache[int, user](c), 7); !ok || v != (user{7, "ada"}) {
		t.Fatalf("%+v %v", v, ok)
	}
	if keys := st.Keys(""); len(keys) != 1 || keys[0] != "users:7" {
		t.Fatalf("keys are namespaced by cache name so caches can share a store: %v", keys)
	}
	if ttl := time.Duration(st.lastTTL.Load()); ttl < 50*time.Second || ttl > time.Minute {
		t.Fatalf("the TTL reaches the store: %v", ttl)
	}
	_ = c.Set(ctx, 8, user{8, "x"}, WithNoExpiry())
	if st.lastTTL.Load() != 0 {
		t.Fatal("no-expiry means TTL 0 at the store")
	}
	_ = c.Delete(ctx, 7)
	if _, ok := get(t, Cache[int, user](c), 7); ok {
		t.Fatal("deleted")
	}
}

func TestRemoteStoreFailureDegradesInsteadOfFailing(t *testing.T) {
	st := newFlaky()
	c := remote(st, time.Minute)
	st.fail.Store(true)
	if _, _, err := c.Get(ctx, 1); !errors.Is(err, errStore) {
		t.Fatalf("Get reports store errors: %v", err)
	}
	loads := 0
	v, err := c.GetOrLoad(ctx, 1, func(context.Context) (user, error) { loads++; return user{1, "ada"}, nil })
	if err != nil || v.Name != "ada" || loads != 1 {
		t.Fatalf("a cache outage must not become an application outage: %+v %v", v, err)
	}
	if c.Stats().StoreErrors < 2 {
		t.Fatalf("the failures must be visible in stats: %+v", c.Stats())
	}
	st.fail.Store(false)
	if _, err := c.GetOrLoad(ctx, 1, func(context.Context) (user, error) { loads++; return user{1, "ada"}, nil }); err != nil || loads != 2 {
		t.Fatalf("recovers when the store does (the earlier value was not cached): %v %d", err, loads)
	}
	if _, ok := get(t, Cache[int, user](c), 1); !ok {
		t.Fatal("and now it is cached")
	}
}

func TestRemoteUndecodableValueIsAMissAndIsDropped(t *testing.T) {
	st := newFlaky()
	_ = st.MemoryStore.Set(ctx, "users:1", []byte("{not json"), 0)
	c := remote(st, time.Minute)
	if _, ok := get(t, Cache[int, user](c), 1); ok {
		t.Fatal("garbage must read as a miss (a deploy changed the schema)")
	}
	if len(st.Keys("")) != 0 {
		t.Fatal("and the bad entry is removed so it is not re-read forever")
	}
}

func TestRemoteSharesOneLoad(t *testing.T) {
	c := remote(newFlaky(), time.Minute)
	var loads atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.GetOrLoad(ctx, 1, func(context.Context) (user, error) { loads.Add(1); <-release; return user{1, "a"}, nil })
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("%d loads", loads.Load())
	}
}

func TestTieredPromotionWritesAndSingleLoad(t *testing.T) {
	clk := newClock()
	l1 := NewMemory[int, user](nil, "l1", TTL(time.Hour), WithClock(clk.now))
	st := newFlaky()
	l2 := remote(st, time.Hour)
	tc := NewTiered[int, user](nil, "tiered", l1, l2, time.Minute)

	_ = l2.Set(ctx, 1, user{1, "from-l2"}) // only the shared tier has it
	if v, ok := get(t, Cache[int, user](tc), 1); !ok || v.Name != "from-l2" {
		t.Fatalf("%+v %v", v, ok)
	}
	if _, ok := get(t, Cache[int, user](l1), 1); !ok {
		t.Fatal("an L2 hit is promoted into L1")
	}
	before := st.gets.Load()
	get(t, Cache[int, user](tc), 1)
	if st.gets.Load() != before {
		t.Fatal("the second read is served by L1 without touching the shared store")
	}
	clk.advance(2 * time.Minute) // past the L1 cap, far inside the L2 TTL
	if _, ok := get(t, Cache[int, user](l1), 1); ok {
		t.Fatal("the L1 TTL cap keeps near copies fresher than the shared tier")
	}
	if v, ok := get(t, Cache[int, user](tc), 1); !ok || v.Name != "from-l2" {
		t.Fatal("L2 still has it")
	}

	_ = tc.Set(ctx, 2, user{2, "both"})
	if _, ok := get(t, Cache[int, user](l1), 2); !ok {
		t.Fatal("writes reach L1")
	}
	if _, ok := get(t, Cache[int, user](l2), 2); !ok {
		t.Fatal("and L2")
	}
	_ = tc.Delete(ctx, 2)
	if _, ok := get(t, Cache[int, user](l1), 2); ok {
		t.Fatal("deletes reach L1")
	}
	if _, ok := get(t, Cache[int, user](l2), 2); ok {
		t.Fatal("and L2")
	}

	var loads atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = tc.GetOrLoad(ctx, 3, func(context.Context) (user, error) { loads.Add(1); <-release; return user{3, "loaded"}, nil })
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("one load across both tiers, got %d", loads.Load())
	}
	if _, ok := get(t, Cache[int, user](l1), 3); !ok {
		t.Fatal("a loaded value lands in L1 too")
	}
	l1h, l2h := tc.TierHits()
	if l1h == 0 || l2h == 0 {
		t.Fatalf("both tiers served hits: %d %d", l1h, l2h)
	}
}

func TestTieredSurvivesAFailingSharedStore(t *testing.T) {
	st := newFlaky()
	tc := NewTiered[int, user](nil, "t", NewMemory[int, user](nil, "l1"), remote(st, time.Minute), time.Minute)
	st.fail.Store(true)
	v, err := tc.GetOrLoad(ctx, 1, func(context.Context) (user, error) { return user{1, "ada"}, nil })
	if err != nil || v.Name != "ada" {
		t.Fatalf("%+v %v", v, err)
	}
	if got, ok := get(t, Cache[int, user](tc), 1); !ok || got.Name != "ada" {
		t.Fatal("with the shared store down, L1 still serves what it holds")
	}
}

// ---- stress (run with -race)

func TestConcurrentMixedOperations(t *testing.T) {
	m := NewMemory[int, int](nil, "stress", MaxEntries(64), TTL(5*time.Millisecond))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(g), 1))
			for range 5000 {
				k := r.IntN(200)
				switch r.IntN(4) {
				case 0:
					_ = m.Set(ctx, k, k)
				case 1:
					_ = m.Delete(ctx, k)
				case 2:
					if v, ok, _ := m.Get(ctx, k); ok && v != k {
						t.Errorf("key %d held value %d", k, v)
					}
				default:
					v, err := m.GetOrLoad(ctx, k, func(context.Context) (int, error) { return k, nil })
					if err != nil || v != k {
						t.Errorf("%d %v", v, err)
					}
				}
			}
		}()
	}
	wg.Wait()
	if m.Len() > 64+16 { // per-shard rounding
		t.Fatalf("size bound exceeded: %d", m.Len())
	}
}

func BenchmarkMemoryGetHitParallel(b *testing.B) {
	m := NewMemory[int, int](nil, "b", NoExpiry(), MaxEntries(1<<16))
	for i := range 1024 {
		_ = m.Set(ctx, i, i)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			m.Get(ctx, i&1023)
			i++
		}
	})
}

func BenchmarkMemoryGetOrLoadHit(b *testing.B) {
	m := NewMemory[int, int](nil, "b", NoExpiry())
	_ = m.Set(ctx, 1, 1)
	load := func(context.Context) (int, error) { return 1, nil }
	b.ReportAllocs()
	for b.Loop() {
		_, _ = m.GetOrLoad(ctx, 1, load)
	}
}
