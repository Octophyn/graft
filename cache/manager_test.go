package cache

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

type muser struct {
	ID   int
	Name string
}

// mgrStore is a MemoryStore that can be switched to failing, and records
// lifecycle calls.
type mgrStore struct {
	*MemoryStore
	down   atomic.Bool
	closed atomic.Bool
}

var errMgrDown = errors.New("store down")

func (s *mgrStore) Get(c context.Context, k string) ([]byte, bool, error) {
	if s.down.Load() {
		return nil, false, errMgrDown
	}
	return s.MemoryStore.Get(c, k)
}
func (s *mgrStore) Set(c context.Context, k string, v []byte, ttl time.Duration) error {
	if s.down.Load() {
		return errMgrDown
	}
	return s.MemoryStore.Set(c, k, v, ttl)
}
func (s *mgrStore) Delete(c context.Context, k string) error {
	if s.down.Load() {
		return errMgrDown
	}
	return s.MemoryStore.Delete(c, k)
}
func (s *mgrStore) Close() error       { s.closed.Store(true); return nil }
func (s *mgrStore) HealthName() string { return "flaky" }
func (s *mgrStore) HealthCheck(context.Context) error {
	if s.down.Load() {
		return errMgrDown
	}
	return nil
}

func newMgrStore() *mgrStore { return &mgrStore{MemoryStore: NewMemoryStore()} }

func flakyDriver(s *mgrStore) Driver {
	return StoreDriver("flaky", func(context.Context, OpenInput) (Store, error) { return s, nil })
}

func mgr(t *testing.T, cfg map[string]any, opts ...ModuleOption) (*Manager, *Registry) {
	t.Helper()
	raw := config.FromMap(cfg)
	cc, err := config.Bind[Config](raw, "cache")
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(cc)
	var set Drivers
	for _, o := range opts {
		o(&set)
	}
	m, err := NewManager(cc, raw, reg, quiet, set)
	if err != nil {
		t.Fatal(err)
	}
	return m, reg
}

func TestDefaultsToMemory(t *testing.T) {
	m, _ := mgr(t, nil)
	c, err := Typed[int, muser](m, "users")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.(*Memory[int, muser]); !ok {
		t.Fatalf("default driver is memory, got %T", c)
	}
}

func TestConfigSelectsDriverAndSharesStoreAcrossCaches(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, map[string]any{"cache.driver": "flaky"}, WithDriver(flakyDriver(s)))
	users := MustTyped[int, muser](m, "users")
	other := MustTyped[int, string](m, "other")
	_ = users.Set(ctx, 1, muser{1, "ann"})
	_ = other.Set(ctx, 1, "x")
	if v, ok := get(t, users, 1); !ok || v.Name != "ann" {
		t.Fatalf("round trip through the store: %v %v", v, ok)
	}
	if len(s.Keys("")) != 2 {
		t.Fatalf("both caches write to the one store, namespaced by name: %v", s.Keys(""))
	}
}

func TestUnknownDriverFailsStartupListingTheRegistered(t *testing.T) {
	raw := config.FromMap(map[string]any{"cache.driver": "redis"})
	cc, _ := config.Bind[Config](raw, "cache")
	_, err := NewManager(cc, raw, NewRegistry(cc), quiet, Drivers{})
	if err == nil || !strings.Contains(err.Error(), `"redis"`) || !strings.Contains(err.Error(), "memory") {
		t.Fatalf("want an error naming the driver and the registered ones, got %v", err)
	}
}

func TestDuplicateDriverAndCacheNames(t *testing.T) {
	raw := config.FromMap(nil)
	cc, _ := config.Bind[Config](raw, "cache")
	var set Drivers
	WithDriver(flakyDriver(newMgrStore()))(&set)
	WithDriver(flakyDriver(newMgrStore()))(&set)
	if _, err := NewManager(cc, raw, NewRegistry(cc), quiet, set); err == nil {
		t.Fatal("registering a driver name twice must fail")
	}
	m, _ := mgr(t, nil)
	MustTyped[int, int](m, "n")
	if _, err := Typed[int, int](m, "n"); err == nil {
		t.Fatal("a cache name can be created once, not silently panic in the registry")
	}
}

func TestNamedInstancesAndPerCacheConfig(t *testing.T) {
	shared, reporting := newMgrStore(), newMgrStore()
	drv := StoreDriver("flaky", func(_ context.Context, in OpenInput) (Store, error) {
		if in.Instance == "reporting" {
			if in.Section("flaky") != "cache.instances.reporting.flaky" {
				t.Errorf("section = %q", in.Section("flaky"))
			}
			return reporting, nil
		}
		if in.Section("flaky") != "cache.flaky" {
			t.Errorf("default section = %q", in.Section("flaky"))
		}
		return shared, nil
	})
	m, _ := mgr(t, map[string]any{
		"cache.driver":                     "flaky",
		"cache.instances.reporting.driver": "flaky",
		"cache.caches.stats.instance":      "reporting",
		"cache.caches.stats.ttl":           "9m",
	}, WithDriver(drv))
	MustTyped[int, int](m, "plain").Set(ctx, 1, 1)
	MustTyped[int, int](m, "stats").Set(ctx, 1, 1)
	if len(shared.Keys("")) != 1 || len(reporting.Keys("")) != 1 {
		t.Fatalf("each cache goes to its configured instance: %v / %v", shared.Keys(""), reporting.Keys(""))
	}
}

func TestUnconfiguredInstanceIsAnError(t *testing.T) {
	m, _ := mgr(t, map[string]any{"cache.caches.x.instance": "nowhere"})
	if _, err := Typed[int, int](m, "x"); err == nil || !strings.Contains(err.Error(), "cache.instances.nowhere.driver") {
		t.Fatalf("want a pointer to the missing setting, got %v", err)
	}
	// a failed build must not burn the name
	if _, err := Typed[int, int](m, "x"); err == nil || strings.Contains(err.Error(), "already created") {
		t.Fatalf("a failed build must release the name, got %v", err)
	}
}

func TestFailOpenTurnsStoreErrorsIntoMisses(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, map[string]any{"cache.driver": "flaky"}, WithDriver(flakyDriver(s)))
	c := MustTyped[int, muser](m, "users")
	_ = c.Set(ctx, 1, muser{1, "ann"})
	s.down.Store(true)
	if _, ok, err := c.Get(ctx, 1); ok || err != nil {
		t.Fatalf("fail_open: a down store is a miss, not an error (ok=%v err=%v)", ok, err)
	}
	if err := c.Set(ctx, 2, muser{}); err != nil {
		t.Fatalf("fail_open Set: %v", err)
	}
	if err := c.Delete(ctx, 1); err != nil {
		t.Fatalf("fail_open Delete: %v", err)
	}
	loads := 0
	v, err := c.GetOrLoad(ctx, 3, func(context.Context) (muser, error) { loads++; return muser{3, "cy"}, nil })
	if err != nil || v.ID != 3 || loads != 1 {
		t.Fatalf("GetOrLoad must fall through to the loader: %v %v loads=%d", v, err, loads)
	}
}

func TestFailClosedReturnsStoreErrors(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, map[string]any{"cache.driver": "flaky", "cache.on_error": "fail_closed"}, WithDriver(flakyDriver(s)))
	c := MustTyped[int, muser](m, "users")
	s.down.Store(true)
	if _, _, err := c.Get(ctx, 1); !errors.Is(err, errMgrDown) {
		t.Fatalf("Get must surface the error: %v", err)
	}
	if _, err := c.GetOrLoad(ctx, 1, func(context.Context) (muser, error) { return muser{}, nil }); !errors.Is(err, errMgrDown) {
		t.Fatalf("GetOrLoad must surface the read error: %v", err)
	}
}

func TestInvalidOnErrorIsRejected(t *testing.T) {
	if _, err := config.Bind[Config](config.FromMap(map[string]any{"cache.on_error": "maybe"}), "cache"); err == nil {
		t.Fatal("on_error must be validated")
	}
}

func TestNearCacheTiersOverTheStore(t *testing.T) {
	s := newMgrStore()
	m, reg := mgr(t, map[string]any{"cache.driver": "flaky", "cache.caches.users.near": "1m"}, WithDriver(flakyDriver(s)))
	c := MustTyped[int, muser](m, "users")
	_ = c.Set(ctx, 1, muser{1, "ann"})
	s.down.Store(true) // L1 still serves it
	if v, ok := get(t, c, 1); !ok || v.Name != "ann" {
		t.Fatalf("near cache should serve while the store is down: %v %v", v, ok)
	}
	st := reg.Stats()
	for _, n := range []string{"users", "users/near", "users/shared"} {
		if _, ok := st[n]; !ok {
			t.Fatalf("missing stats for %q in %v", n, st)
		}
	}
}

func TestWithInstanceGivesCredentialsInCode(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, nil, WithInstance("default", StoreBackend(s)))
	c := MustTyped[int, int](m, "n")
	_ = c.Set(ctx, 1, 1)
	if len(s.Keys("")) != 1 {
		t.Fatal("an instance supplied in code must win over the configured driver")
	}
}

type typedBackend struct{ localBackend }

func (typedBackend) NewCache(name string, opts ...Option) (Cache[string, string], error) {
	return NewMemory[string, string](nil, name, opts...), nil
}

func TestTypedProviderEscapeHatch(t *testing.T) {
	m, _ := mgr(t, nil, WithInstance("default", typedBackend{}))
	if _, err := Typed[string, string](m, "native"); err != nil {
		t.Fatal(err)
	}
	// other types fall back to the backend's Store, which is nil: in-process
	if c := MustTyped[int, int](m, "other"); c == nil {
		t.Fatal("unreachable")
	}
}

func TestDisabledMakesEveryCacheAPassThrough(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, map[string]any{"cache.driver": "flaky", "cache.enabled": false}, WithDriver(flakyDriver(s)))
	c := MustTyped[int, int](m, "n")
	_ = c.Set(ctx, 1, 1)
	if _, ok := get(t, c, 1); ok || len(s.Keys("")) != 0 {
		t.Fatal("cache.enabled=false must bypass every backend")
	}
}

func TestLifecycleHealthAndMetrics(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, map[string]any{"cache.driver": "flaky"}, WithDriver(flakyDriver(s)))
	var _ graft.HealthChecker = m
	var _ graft.MetricsSource = m
	if err := m.HealthCheck(ctx); err != nil {
		t.Fatal(err)
	}
	s.down.Store(true)
	if err := m.HealthCheck(ctx); !errors.Is(err, errMgrDown) {
		t.Fatalf("manager health reflects its backends: %v", err)
	}
	if err := m.Stop(ctx); err != nil || !s.closed.Load() {
		t.Fatalf("Stop must close the backends: %v closed=%v", err, s.closed.Load())
	}
}
