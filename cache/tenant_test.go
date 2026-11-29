package cache

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

func tctx(t string) context.Context { return graft.WithTenant(context.Background(), t) }

func TestTenantCachesNeverShareEntries(t *testing.T) {
	c := NewTenantMemory[int, string](nil, "users", TTL(time.Minute))
	acme, globex := tctx("acme"), tctx("globex")
	if err := c.Set(acme, 7, "acme's user 7"); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := c.Get(acme, 7); err != nil || !ok || v != "acme's user 7" {
		t.Fatalf("%q %v %v", v, ok, err)
	}
	if _, ok, _ := c.Get(globex, 7); ok {
		t.Fatal("globex must not see acme's entry for the same key")
	}
	_ = c.Set(globex, 7, "globex's user 7")
	if v, _, _ := c.Get(acme, 7); v != "acme's user 7" {
		t.Fatalf("a write by another tenant does not overwrite: %q", v)
	}
	if err := c.Delete(globex, 7); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := c.Get(acme, 7); !ok || v != "acme's user 7" {
		t.Fatal("a delete by another tenant must not remove acme's entry")
	}
	if _, ok, _ := c.Get(globex, 7); ok {
		t.Fatal("it removed globex's own")
	}
}

func TestTenantCacheFailsClosedWithoutATenant(t *testing.T) {
	c := NewTenantMemory[int, string](nil, "users")
	ctx := context.Background()
	var loads atomic.Int32
	checks := map[string]error{}
	_, _, checks["Get"] = c.Get(ctx, 1)
	checks["Set"] = c.Set(ctx, 1, "x")
	checks["Delete"] = c.Delete(ctx, 1)
	_, checks["GetOrLoad"] = c.GetOrLoad(ctx, 1, func(context.Context) (string, error) { loads.Add(1); return "x", nil })
	for op, err := range checks {
		if !errors.Is(err, ErrNoTenant) {
			t.Errorf("%s without a tenant must be an error, never a shared entry: %v", op, err)
		}
	}
	if loads.Load() != 0 {
		t.Fatal("the loader must not run (and its result must not be cached) without a tenant")
	}
	for _, bad := range []string{"a:b", "a/b", "a b"} {
		if err := c.Set(tctx(bad), 1, "x"); err == nil {
			t.Errorf("tenant %q could collide with another in a shared store", bad)
		}
	}
}

func TestTenantLoadsAreSharedWithinATenantOnly(t *testing.T) {
	c := NewTenantMemory[int, string](nil, "users")
	var loadsAcme, loadsGlobex atomic.Int32
	release := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan string, 20)
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			v, _ := c.GetOrLoad(tctx("acme"), 1, func(context.Context) (string, error) { loadsAcme.Add(1); <-release; return "acme", nil })
			results <- v
		}()
		go func() {
			defer wg.Done()
			v, _ := c.GetOrLoad(tctx("globex"), 1, func(context.Context) (string, error) { loadsGlobex.Add(1); <-release; return "globex", nil })
			results <- v
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	close(results)
	counts := map[string]int{}
	for v := range results {
		counts[v]++
	}
	if loadsAcme.Load() != 1 || loadsGlobex.Load() != 1 {
		t.Fatalf("one load per tenant and key (acme %d, globex %d)", loadsAcme.Load(), loadsGlobex.Load())
	}
	if counts["acme"] != 8 || counts["globex"] != 8 {
		t.Fatalf("each tenant got its own result, never the other's: %v", counts)
	}
}

func TestTenantRemoteNamesKeysByTenantInTheSharedStore(t *testing.T) {
	store := NewMemoryStore()
	c := NewTenantRemote[int, string](nil, "users", store, nil, nil, TTL(time.Minute))
	_ = c.Set(tctx("acme"), 7, "a")
	_ = c.Set(tctx("globex"), 7, "g")
	keys := strings.Join(store.Keys(""), ",")
	if !strings.Contains(keys, "users:acme:7") || !strings.Contains(keys, "users:globex:7") {
		t.Fatalf("%s", keys)
	}
	if v, ok, _ := c.Get(tctx("acme"), 7); !ok || v != `a` {
		t.Fatalf("%q %v", v, ok)
	}
	if _, ok, _ := c.Get(tctx("other"), 7); ok {
		t.Fatal("isolated in the shared store too")
	}
	// a custom key function
	c2 := NewTenantRemote[int, string](nil, "ids", store, nil, func(k int) string { return "id" + string(rune('0'+k)) })
	_ = c2.Set(tctx("acme"), 3, "x")
	if !strings.Contains(strings.Join(store.Keys(""), ","), "ids:acme:id3") {
		t.Fatal(store.Keys(""))
	}
}

func TestTenantCachesComposeWithTiered(t *testing.T) {
	l1 := NewTenantMemory[int, string](nil, "l1", TTL(time.Minute))
	l2 := NewTenantRemote[int, string](nil, "l2", NewMemoryStore(), nil, nil, TTL(time.Minute))
	tiered := NewTiered[int, string](nil, "t", l1, l2, time.Minute)
	var loads atomic.Int32
	load := func(ctx context.Context) (string, error) { loads.Add(1); return "v-" + graft.TenantFrom(ctx), nil }
	for _, tn := range []string{"acme", "globex", "acme", "globex"} {
		v, err := tiered.GetOrLoad(tctx(tn), 1, load)
		if err != nil || v != "v-"+tn {
			t.Fatalf("%s: %q %v", tn, v, err)
		}
	}
	if loads.Load() != 2 {
		t.Fatalf("one load per tenant, then both tiers serve: %d", loads.Load())
	}
	if _, err := tiered.GetOrLoad(context.Background(), 1, load); !errors.Is(err, ErrNoTenant) {
		t.Fatalf("%v", err)
	}
}
