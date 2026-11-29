package redis

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/config"
)

var (
	_ cache.Store         = (*Store)(nil)
	_ graft.HealthChecker = (*Store)(nil)
	_ graft.MetricsSource = (*Store)(nil)
)

func newStore(t *testing.T, prefix string) (*Store, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	s, err := New(Options{Addrs: []string{mr.Addr()}, KeyPrefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, mr
}

func TestStoreContract(t *testing.T) {
	s, mr := newStore(t, "")
	ctx := context.Background()
	if _, ok, err := s.Get(ctx, "nope"); ok || err != nil {
		t.Fatalf("a missing key is a miss, not an error: ok=%v err=%v", ok, err)
	}
	if err := s.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := s.Get(ctx, "k"); !ok || string(v) != "v" {
		t.Fatalf("round trip: %q %v", v, ok)
	}
	if ttl := mr.TTL("k"); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("ttl must be applied: %v", ttl)
	}
	mr.FastForward(2 * time.Minute)
	if _, ok, _ := s.Get(ctx, "k"); ok {
		t.Fatal("an expired key must be a miss")
	}
	_ = s.Set(ctx, "forever", []byte("x"), 0)
	if mr.TTL("forever") != 0 {
		t.Fatal("zero ttl means no expiry")
	}
	_ = s.Set(ctx, "sub", []byte("x"), 1500*time.Millisecond)
	if mr.TTL("sub") != 1500*time.Millisecond {
		t.Fatalf("sub-second precision is kept: %v", mr.TTL("sub"))
	}
	_ = s.Delete(ctx, "forever")
	if mr.Exists("forever") {
		t.Fatal("delete")
	}
	if err := s.Delete(ctx, "never-existed"); err != nil {
		t.Fatalf("deleting a missing key is fine: %v", err)
	}
}

func TestKeyPrefixIsolatesApplications(t *testing.T) {
	mr := miniredis.RunT(t)
	a, _ := New(Options{Addrs: []string{mr.Addr()}, KeyPrefix: "a:"})
	b, _ := New(Options{Addrs: []string{mr.Addr()}, KeyPrefix: "b:"})
	defer a.Close()
	defer b.Close()
	ctx := context.Background()
	_ = a.Set(ctx, "k", []byte("from-a"), 0)
	if !mr.Exists("a:k") {
		t.Fatal("the prefix is applied on the wire")
	}
	if _, ok, _ := b.Get(ctx, "k"); ok {
		t.Fatal("another prefix must not see the key")
	}
}

func TestWorksUnderRemoteAndTiered(t *testing.T) {
	s, mr := newStore(t, "app:")
	type user struct{ Name string }
	var loads atomic.Int32
	load := func(ctx context.Context, id int) (user, error) { loads.Add(1); return user{"ada"}, nil }

	remote := cache.NewRemote[int, user](nil, "users", s, nil, nil, cache.TTL(time.Minute))
	l1 := cache.NewMemory[int, user](nil, "users-l1", cache.TTL(time.Second))
	tiered := cache.NewTiered[int, user](nil, "users-t", l1, remote, time.Second)
	get := cache.Wrap(load, tiered)

	for range 3 {
		if u, err := get(context.Background(), 7); err != nil || u.Name != "ada" {
			t.Fatal(u, err)
		}
	}
	if loads.Load() != 1 {
		t.Fatalf("one load, then served from cache: %d", loads.Load())
	}
	if !mr.Exists("app:users:7") {
		t.Fatalf("stored as <prefix><cache>:<key>: %v", mr.Keys())
	}
	// A second process (fresh L1) is served from Redis, not the loader.
	l1b := cache.NewMemory[int, user](nil, "users-l1b", cache.TTL(time.Second))
	get2 := cache.Wrap(load, cache.NewTiered[int, user](nil, "users-t2", l1b, remote, time.Second))
	if u, _ := get2(context.Background(), 7); u.Name != "ada" || loads.Load() != 1 {
		t.Fatalf("shared across instances: loads=%d", loads.Load())
	}
}

func TestRedisDownDegradesAndReadinessReportsIt(t *testing.T) {
	s, mr := newStore(t, "")
	if err := s.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	remote := cache.NewRemote[string, string](nil, "c", s, nil, nil)
	mr.Close()
	if err := s.HealthCheck(context.Background()); err == nil {
		t.Fatal("readiness must report an unreachable Redis")
	}
	var loads int
	v, err := remote.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) { loads++; return "loaded", nil })
	if err != nil || v != "loaded" || loads != 1 {
		t.Fatalf("a dead Redis must not fail the request: %q %v", v, err)
	}
	if _, _, err := s.Get(context.Background(), "k"); err == nil {
		t.Fatal("Get reports the failure to callers that care")
	}
}

func TestMetrics(t *testing.T) {
	s, _ := newStore(t, "")
	ctx := context.Background()
	_ = s.Set(ctx, "a", []byte("1"), 0)
	s.Get(ctx, "a")
	s.Get(ctx, "missing")
	_ = s.Delete(ctx, "a")
	got := map[string]float64{}
	for _, m := range s.Metrics() {
		got[m.Name+m.Labels["op"]] = m.Value
	}
	want := map[string]float64{"graft_redis_operations_totalget": 2, "graft_redis_operations_totalset": 1,
		"graft_redis_operations_totaldelete": 1, "graft_redis_hits_total": 1, "graft_redis_errors_total": 0}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestFromConfig(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireAuth("s3cret")
	cfg := config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{
		"addrs": []string{mr.Addr()}, "password": "s3cret", "key_prefix": "x:", "read_timeout": "1s"}}})
	s, err := FromConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Set(context.Background(), "k", []byte("v"), 0); err != nil || !mr.Exists("x:k") {
		t.Fatalf("settings come from the cache.redis section: %v", err)
	}
	wrong := config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{"addrs": []string{mr.Addr()}, "password": "bad"}}})
	bad, _ := FromConfig(wrong, nil)
	defer bad.Close()
	if err := bad.HealthCheck(context.Background()); err == nil {
		t.Fatal("a wrong password must fail the health check")
	}
	if _, err := FromConfig(config.FromMap(map[string]any{}), nil); err == nil || !strings.Contains(err.Error(), "addrs") {
		t.Fatalf("cache.redis.addrs is required: %v", err)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("New without addresses must fail")
	}
}

func TestDriverThroughTheManager(t *testing.T) {
	mr := miniredis.RunT(t)
	raw := config.FromMap(map[string]any{
		"cache.driver":                           "redis",
		"cache.redis.addrs":                      []any{mr.Addr()},
		"cache.redis.key_prefix":                 "app:",
		"cache.instances.other.driver":           "redis",
		"cache.instances.other.redis.addrs":      []any{mr.Addr()},
		"cache.instances.other.redis.key_prefix": "other:",
		"cache.caches.b.instance":                "other",
	})
	cc, err := config.Bind[cache.Config](raw, "cache")
	if err != nil {
		t.Fatal(err)
	}
	var set cache.Drivers
	Driver()(&set)
	m, err := cache.NewManager(cc, raw, cache.NewRegistry(cc), nil, set)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a, err := cache.Typed[int, string](m, "a")
	if err != nil {
		t.Fatal(err)
	}
	b := cache.MustTyped[int, string](m, "b")
	_ = a.Set(ctx, 1, "x")
	_ = b.Set(ctx, 1, "y")
	if !mr.Exists("app:a:1") || !mr.Exists("other:b:1") {
		t.Fatalf("each cache lands in its instance's prefix: %v", mr.Keys())
	}
	if err := m.HealthCheck(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(m.Metrics()); got == 0 {
		t.Fatal("redis metrics must be reported through the manager")
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}
