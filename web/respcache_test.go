package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

type product struct {
	ID    int    `json:"id"`
	Price int    `json:"price"`
	Owner string `json:"owner,omitempty"`
}

type idReqC struct {
	ID Path[int]
}

func cacheGet(t *testing.T, h http.Handler, target string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", target, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestResponseCacheServesRepeatsAndRebuildsTheEnvelope(t *testing.T) {
	r := NewRouter()
	r.Use(RequestID())
	var runs atomic.Int32
	Get(r, "/products/{id}", Endpoint[idReqC, product]{Name: "products.get", Cache: CacheFor(time.Minute),
		Run: func(_ context.Context, in idReqC) (product, error) {
			runs.Add(1)
			if in.ID.Value == 404 {
				return product{}, ErrPreconditionFailed // an error is never cached
			}
			return product{ID: in.ID.Value, Price: 10 * int(runs.Load())}, nil
		}})
	h := r.Handler()
	a := cacheGet(t, h, "/products/1")
	b := cacheGet(t, h, "/products/1")
	if a.Code != 200 || b.Code != 200 || runs.Load() != 1 {
		t.Fatalf("the second request is served from the cache: runs=%d", runs.Load())
	}
	if a.Header().Get("X-Cache") != "MISS" || b.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("X-Cache: %q %q", a.Header().Get("X-Cache"), b.Header().Get("X-Cache"))
	}
	if !strings.Contains(b.Body.String(), `"price":10`) || a.Body.String() == b.Body.String() {
		t.Fatalf("same data, but each envelope has its own request id:\n%s\n%s", a.Body, b.Body)
	}
	cacheGet(t, h, "/products/2")
	cacheGet(t, h, "/products/1?x=1")
	if runs.Load() != 3 {
		t.Fatalf("path and query are part of the key: %d", runs.Load())
	}
	cacheGet(t, h, "/products/404")
	cacheGet(t, h, "/products/404")
	if runs.Load() != 5 {
		t.Fatalf("errors are not cached: %d", runs.Load())
	}

	// Invalidation by name: the next request runs the handler again.
	if err := r.InvalidateCache(context.Background(), "products.get"); err != nil {
		t.Fatal(err)
	}
	if w := cacheGet(t, h, "/products/1"); w.Header().Get("X-Cache") != "MISS" || !strings.Contains(w.Body.String(), `"price":60`) {
		t.Fatalf("after invalidation: %s %s", w.Header().Get("X-Cache"), w.Body)
	}

	var desc string
	for _, ep := range r.Describe(AppDoc{}, Config{}).Endpoints {
		if ep.Behaviour != nil {
			desc = ep.Behaviour.Cache
		}
	}
	if desc != "1m0s" {
		t.Fatalf("descriptor: %q", desc)
	}
}

// identityGuard authenticates "Authorization: user-X" as subject X, the way
// the security module would.
type identityGuard struct{}

func (identityGuard) Authorize(r *http.Request, a Access) (*http.Request, error) {
	ctx := r.Context()
	if v := r.Header.Get("Authorization"); v != "" {
		ctx = graft.WithIdentity(ctx, graft.Identity{Subject: strings.TrimPrefix(v, "user-"), Source: "test"})
	} else if a.Auth != nil {
		return r, errors.New("unauthenticated")
	}
	if tn := r.Header.Get("X-Tenant"); tn != "" {
		ctx = graft.WithTenant(ctx, tn)
	}
	return r.WithContext(ctx), nil
}

// On an authenticated endpoint each caller has their own entries, and each
// tenant always has its own: one never sees another's response.
func TestResponseCacheIsolatesCallersAndTenants(t *testing.T) {
	r := NewRouter()
	r.SetGuard(identityGuard{})
	var runs atomic.Int32
	Get(r, "/me/cart", Endpoint[Empty, product]{Auth: Authenticated(), Cache: CacheFor(time.Minute),
		Run: func(ctx context.Context, _ Empty) (product, error) {
			runs.Add(1)
			id, _ := graft.IdentityFrom(ctx)
			return product{Owner: id.Subject + "@" + graft.TenantFrom(ctx)}, nil
		}})
	Get(r, "/catalog", Endpoint[Empty, product]{Auth: Authenticated(), Cache: CacheFor(time.Minute).Shared(),
		Run: func(context.Context, Empty) (product, error) { runs.Add(1); return product{ID: 7}, nil }})
	h := r.Handler()
	alice := cacheGet(t, h, "/me/cart", "Authorization", "user-alice", "X-Tenant", "acme")
	bob := cacheGet(t, h, "/me/cart", "Authorization", "user-bob", "X-Tenant", "acme")
	aliceGlobex := cacheGet(t, h, "/me/cart", "Authorization", "user-alice", "X-Tenant", "globex")
	again := cacheGet(t, h, "/me/cart", "Authorization", "user-alice", "X-Tenant", "acme")
	if !strings.Contains(alice.Body.String(), "alice@acme") || !strings.Contains(bob.Body.String(), "bob@acme") ||
		!strings.Contains(aliceGlobex.Body.String(), "alice@globex") || again.Header().Get("X-Cache") != "HIT" ||
		!strings.Contains(again.Body.String(), "alice@acme") {
		t.Fatalf("per caller and per tenant:\n%s\n%s\n%s\n%s", alice.Body, bob.Body, aliceGlobex.Body, again.Body)
	}
	if w := cacheGet(t, h, "/me/cart"); w.Code == 200 {
		t.Fatal("an unauthenticated request never reaches the cache")
	}
	runs.Store(0)
	cacheGet(t, h, "/catalog", "Authorization", "user-alice")
	if w := cacheGet(t, h, "/catalog", "Authorization", "user-bob"); w.Header().Get("X-Cache") != "HIT" || runs.Load() != 1 {
		t.Fatal("Shared: one entry for every caller")
	}
}

func TestResponseCacheVaryByAndStampede(t *testing.T) {
	r := NewRouter()
	var runs atomic.Int32
	release := make(chan struct{})
	Get(r, "/greeting", Endpoint[Empty, product]{Cache: CacheFor(time.Minute).VaryBy("Accept-Language"),
		Run: func(context.Context, Empty) (product, error) { runs.Add(1); <-release; return product{ID: 1}, nil }})
	h := r.Handler()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { cacheGet(t, h, "/greeting", "Accept-Language", "en") })
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("concurrent misses of one key run the handler once: %d", runs.Load())
	}
	cacheGet(t, h, "/greeting", "Accept-Language", "fr")
	if runs.Load() != 2 {
		t.Fatalf("VaryBy: %d", runs.Load())
	}
}

// Two instances sharing a store: an invalidation on one reaches the other
// within a second.
func TestResponseCacheSharedStoreInvalidation(t *testing.T) {
	store := newMemoryResponses(100)
	var runs atomic.Int32
	mk := func() http.Handler {
		r := NewRouter()
		r.SetResponseCache(store)
		Get(r, "/p", Endpoint[Empty, product]{Name: "p", Cache: CacheFor(time.Minute),
			Run: func(context.Context, Empty) (product, error) { return product{ID: int(runs.Add(1))}, nil }})
		return r.Handler()
	}
	a, b := mk(), mk()
	cacheGet(t, a, "/p")
	if w := cacheGet(t, b, "/p"); w.Header().Get("X-Cache") != "HIT" {
		t.Fatal("the other instance answers from the shared store")
	}
	ra := NewRouter()
	ra.SetResponseCache(store)
	_ = ra.InvalidateCache(context.Background(), "GET /p") // by pattern, from anywhere
	time.Sleep(1100 * time.Millisecond)
	if w := cacheGet(t, b, "/p"); w.Header().Get("X-Cache") != "MISS" {
		t.Fatal("the invalidation reached the other instance")
	}
}

func TestResponseCacheRegistrationChecks(t *testing.T) {
	for name, f := range map[string]func(){
		"POST": func() {
			Post(NewRouter(), "/x", Endpoint[Empty, product]{Cache: CacheFor(time.Minute),
				Run: func(context.Context, Empty) (product, error) { return product{}, nil }})
		},
		"Responder": func() {
			Get(NewRouter(), "/x", Endpoint[Empty, Decorated[product]]{Cache: CacheFor(time.Minute),
				Run: func(context.Context, Empty) (Decorated[product], error) { return Decorated[product]{}, nil }})
		},
		"zero TTL": func() { CacheFor(0) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: want a panic", name)
				}
			}()
			f()
		}()
	}
	if s := CacheFor(time.Minute).Shared().VaryBy("Accept-Language").String(); s != "1m0s, shared, varies by Accept-Language" {
		t.Fatal(s)
	}
	r := NewRouter()
	Get(r, "/h", Handle(func(context.Context, Empty) (product, error) { return product{}, nil }, Cache(CacheFor(time.Minute))))
	if w := cacheGet(t, r.Handler(), "/h"); w.Header().Get("X-Cache") != "MISS" {
		t.Fatal("the Handle option")
	}
}
