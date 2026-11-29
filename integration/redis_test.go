package integration

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Octophyn/graft/cache"
	gredis "github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/config"
)

func redisStore(t *testing.T, prefix string) (*gredis.Store, *goredis.Client) {
	t.Helper()
	addr := need(t, "GRAFT_IT_REDIS_ADDR")
	s, err := gredis.New(gredis.Options{Addrs: []string{addr}, KeyPrefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	raw := goredis.NewClient(&goredis.Options{Addr: addr})
	t.Cleanup(func() { _ = raw.Close() })
	return s, raw
}

func uniq(t *testing.T) string { return fmt.Sprintf("it:%s:%d:", t.Name(), time.Now().UnixNano()) }

func TestRedisStoreContract(t *testing.T) {
	p := uniq(t)
	s, raw := redisStore(t, p)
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
	if ttl := raw.PTTL(ctx, p+"k").Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("ttl must be applied: %v", ttl)
	}
	_ = s.Set(ctx, "sub", []byte("x"), 1500*time.Millisecond)
	if ttl := raw.PTTL(ctx, p+"sub").Val(); ttl <= 0 || ttl > 1500*time.Millisecond {
		t.Fatalf("sub-second precision is kept: %v", ttl)
	}
	_ = s.Set(ctx, "forever", []byte("x"), 0)
	if ttl := raw.PTTL(ctx, p+"forever").Val(); ttl != -1 {
		t.Fatalf("zero ttl means no expiry (PTTL -1): %v", ttl)
	}
	_ = s.Set(ctx, "short", []byte("x"), 300*time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	if _, ok, _ := s.Get(ctx, "short"); ok {
		t.Fatal("an expired key must be a miss on a real server")
	}
	if err := s.Delete(ctx, "forever"); err != nil {
		t.Fatal(err)
	}
	if raw.Exists(ctx, p+"forever").Val() != 0 {
		t.Fatal("delete")
	}
	if err := s.Delete(ctx, "never-existed"); err != nil {
		t.Fatalf("deleting a missing key is fine: %v", err)
	}
	// binary-safe, empty and large values
	bin := []byte{0, 1, 2, 0xff, '\n', '\r', 0}
	big := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB
	for name, v := range map[string][]byte{"bin": bin, "empty": {}, "big": big} {
		if err := s.Set(ctx, name, v, time.Minute); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, ok, err := s.Get(ctx, name)
		if err != nil || !ok || !bytes.Equal(got, v) {
			t.Fatalf("%s: value changed in transit (len %d -> %d, ok=%v, err=%v)", name, len(v), len(got), ok, err)
		}
	}
}

func TestRedisKeyPrefixIsolatesApplications(t *testing.T) {
	a, raw := redisStore(t, uniq(t)+"a:")
	b, _ := redisStore(t, uniq(t)+"b:")
	ctx := context.Background()
	_ = a.Set(ctx, "k", []byte("from-a"), time.Minute)
	if _, ok, _ := b.Get(ctx, "k"); ok {
		t.Fatal("another prefix must not see the key")
	}
	_ = raw
}

func TestRedisTieredSharedAcrossInstancesAndStampede(t *testing.T) {
	s, _ := redisStore(t, uniq(t))
	type user struct{ Name string }
	var loads atomic.Int32
	load := func(context.Context, int) (user, error) {
		loads.Add(1)
		time.Sleep(50 * time.Millisecond)
		return user{"ada"}, nil
	}
	remote := cache.NewRemote[int, user](nil, "users", s, nil, nil, cache.TTL(time.Minute))
	tiered := cache.NewTiered[int, user](nil, "t1", cache.NewMemory[int, user](nil, "l1", cache.TTL(time.Second)), remote, time.Second)
	get := cache.Wrap(load, tiered)

	// stampede: 100 concurrent misses for one key load once
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if u, err := get(context.Background(), 7); err != nil || u.Name != "ada" {
				t.Error(u, err)
			}
		}()
	}
	wg.Wait()
	if loads.Load() != 1 {
		t.Fatalf("a stampede must collapse to one load: %d", loads.Load())
	}
	// a second process (empty L1) is served from Redis
	get2 := cache.Wrap(load, cache.NewTiered[int, user](nil, "t2", cache.NewMemory[int, user](nil, "l1b", cache.TTL(time.Second)), remote, time.Second))
	if u, _ := get2(context.Background(), 7); u.Name != "ada" || loads.Load() != 1 {
		t.Fatalf("shared across instances: loads=%d", loads.Load())
	}
}

func TestRedisConcurrentUse(t *testing.T) {
	s, _ := redisStore(t, uniq(t))
	ctx := context.Background()
	var wg sync.WaitGroup
	for g := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				k := fmt.Sprintf("g%d-%d", g, i)
				if err := s.Set(ctx, k, []byte(k), time.Minute); err != nil {
					t.Error(err)
					return
				}
				if v, ok, err := s.Get(ctx, k); err != nil || !ok || string(v) != k {
					t.Errorf("%s: %q %v %v", k, v, ok, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Redis is killed and restarted underneath a live client: requests degrade
// (the cache fails open, the loader runs) while it is down, health reports it,
// and the same client works again after the server returns, with no restart.
func TestRedisOutageAndRecovery(t *testing.T) {
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman not available")
	}
	if err := exec.Command("podman", "inspect", "graft-it-redis").Run(); err != nil {
		t.Skip("container graft-it-redis not found")
	}
	s, _ := redisStore(t, uniq(t))
	ctx := context.Background()
	remote := cache.NewRemote[string, string](nil, "c", s, nil, nil)
	if err := s.HealthCheck(ctx); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "stop", "-t", "0", "graft-it-redis").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	restarted := false
	t.Cleanup(func() {
		if !restarted {
			_ = exec.Command("podman", "start", "graft-it-redis").Run()
		}
	})
	if err := s.HealthCheck(ctx); err == nil {
		t.Fatal("readiness must report an unreachable Redis")
	}
	var loads int
	start := time.Now()
	v, err := remote.GetOrLoad(ctx, "k", func(context.Context) (string, error) { loads++; return "loaded", nil })
	if err != nil || v != "loaded" || loads != 1 {
		t.Fatalf("a dead Redis must not fail the request: %q %v", v, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("a request during an outage took %v", d)
	}
	t.Logf("request during the outage answered in %v", time.Since(start))
	if err := exec.Command("podman", "start", "graft-it-redis").Run(); err != nil {
		t.Fatal(err)
	}
	restarted = true
	eventually(t, "the client reconnects by itself", 20*time.Second, func() bool { return s.HealthCheck(ctx) == nil })
	if err := s.Set(ctx, "after", []byte("ok"), time.Minute); err != nil {
		t.Fatalf("writes work again after recovery: %v", err)
	}
}

// The same outage through the cache Manager, as an application has it: after
// cache.breaker_failures slow failures the dead Redis is skipped, so requests
// are served by the loader at once instead of each waiting out the timeouts.
// When Redis is back the breaker's probe finds it and caching resumes.
func TestRedisOutageIsSkippedByTheBreaker(t *testing.T) {
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("podman not available")
	}
	if err := exec.Command("podman", "inspect", "graft-it-redis").Run(); err != nil {
		t.Skip("container graft-it-redis not found")
	}
	s, _ := redisStore(t, uniq(t))
	raw := config.FromMap(map[string]any{"cache": map[string]any{"driver": "redis", "breaker_failures": 3, "breaker_cooldown": "500ms"}})
	cc, err := config.Bind[cache.Config](raw, "cache")
	if err != nil {
		t.Fatal(err)
	}
	var set cache.Drivers
	cache.WithInstance("default", gredis.Backend(s))(&set)
	m, err := cache.NewManager(cc, raw, cache.NewRegistry(cc), quiet, set)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cache.Typed[string, string](m, "outage")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var loads atomic.Int32
	load := func(context.Context) (string, error) { loads.Add(1); return "loaded", nil }
	if _, err := c.GetOrLoad(ctx, "k", load); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "stop", "-t", "0", "graft-it-redis").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	restarted := false
	t.Cleanup(func() {
		if !restarted {
			_ = exec.Command("podman", "start", "graft-it-redis").Run()
		}
	})
	slow := time.Now()
	for i := 0; i < 3; i++ { // the failures that trip the breaker (reads, then write-backs)
		if _, err := c.GetOrLoad(ctx, "k"+strconv.Itoa(i), load); err != nil {
			t.Fatalf("fail_open never fails a request: %v", err)
		}
	}
	t.Logf("requests until the breaker tripped: %v", time.Since(slow))
	fast := time.Now()
	for i := range 200 {
		if v, err := c.GetOrLoad(ctx, "f"+strconv.Itoa(i), load); err != nil || v != "loaded" {
			t.Fatalf("served by the loader: %q %v", v, err)
		}
	}
	took := time.Since(fast)
	t.Logf("200 requests with Redis skipped: %v", took)
	if took > time.Second {
		t.Fatalf("with Redis skipped, requests must not wait for it: 200 took %v", took)
	}
	if err := m.HealthCheck(ctx); err == nil {
		t.Fatal("readiness reaches Redis itself, not the breaker: it must report the outage")
	}

	if err := exec.Command("podman", "start", "graft-it-redis").Run(); err != nil {
		t.Fatal(err)
	}
	restarted = true
	eventually(t, "Redis answers", 20*time.Second, func() bool { return s.HealthCheck(ctx) == nil })
	eventually(t, "caching resumes once the probe finds Redis back", 10*time.Second, func() bool {
		_ = c.Set(ctx, "back", "yes")
		v, ok, err := c.Get(ctx, "back")
		return err == nil && ok && v == "yes"
	})
}
