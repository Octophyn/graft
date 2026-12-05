package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// CacheSpec is an endpoint's response cache, declared with CacheFor:
//
//	web.Get(r, "/products/{id}", web.Endpoint[IDReq, Product]{Run: s.Get,
//	    Cache: web.CacheFor(5 * time.Minute)})
//
// A GET or HEAD that succeeds is cached for the TTL, and the same request is
// then answered from the cache without running the handler. The key is the
// endpoint, the path, the query and the tenant, plus the caller's identity on
// endpoints that require authentication (unless Shared), plus any VaryBy
// headers. Caching happens after authorization and validation: a request that
// may not call the endpoint never sees a cached response. The response is
// rebuilt from the cached result, so the envelope carries the new request's
// id. See Router.SetResponseCache for the store and Router.InvalidateCache.
//
// Experimental: response caching may change in a minor release.
type CacheSpec struct {
	TTL    time.Duration
	shared bool
	vary   []string
}

// CacheFor caches successful GET and HEAD responses for ttl.
//
// Experimental: response caching may change in a minor release.
func CacheFor(ttl time.Duration) *CacheSpec {
	if ttl <= 0 {
		panic("web: CacheFor needs a positive TTL")
	}
	return &CacheSpec{TTL: ttl}
}

// Shared returns a copy whose entries are shared by every caller even on an
// endpoint that requires authentication: only for responses that do not
// depend on who asks.
func (c *CacheSpec) Shared() *CacheSpec { d := *c; d.shared = true; return &d }

// VaryBy returns a copy whose key also includes these request headers (such
// as Accept-Language).
func (c *CacheSpec) VaryBy(headers ...string) *CacheSpec {
	d := *c
	d.vary = append(append([]string(nil), c.vary...), headers...)
	return &d
}

// String describes the cache for the docs, e.g. "5m0s, per caller".
func (c *CacheSpec) String() string {
	s := c.TTL.String()
	if c.shared {
		s += ", shared"
	}
	if len(c.vary) > 0 {
		s += ", varies by " + strings.Join(c.vary, ", ")
	}
	return s
}

// Cache is Endpoint.Cache for Handle.
//
// Experimental: response caching may change in a minor release.
func Cache(spec *CacheSpec) EndpointOption { return func(m *endpointMeta) { m.cache = spec } }

// ResponseStore holds cached responses. A cache.Store satisfies it (the cache
// module's memory store, Redis), so several instances can share one cache.
//
// Experimental: response caching may change in a minor release.
type ResponseStore interface {
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}

// SetResponseCache sets the store of cached responses (default: an
// in-process store of up to 10,000 entries). With a shared store (Redis)
// every instance answers from the same cache, and InvalidateCache reaches
// them all within a second.
//
//	graft.Invoke(func(r *web.Router, s *redis.Store) { r.SetResponseCache(s) })
//
// Experimental: response caching may change in a minor release.
func (r *Router) SetResponseCache(s ResponseStore) {
	r.core.respMu.Lock()
	defer r.core.respMu.Unlock()
	r.core.respStore = s
	r.core.respGens = map[string]genEntry{}
}

// InvalidateCache drops every cached response of an endpoint, named by its
// Name or its pattern ("GET /products/{id}"); call it after changing what the
// endpoint returns. Entries are made unreachable at once on this instance and
// within a second on others sharing the store; they expire with their TTL.
//
// Experimental: response caching may change in a minor release.
func (r *Router) InvalidateCache(ctx context.Context, endpoint string) error {
	id := endpoint
	r.core.respMu.Lock()
	if p, ok := r.core.respNames[endpoint]; ok {
		id = p
	}
	r.core.respMu.Unlock()
	gen := newGen()
	if err := r.core.responseStore().Set(ctx, genKey(id), []byte(gen), 0); err != nil {
		return err
	}
	r.core.respMu.Lock()
	r.core.respGens[id] = genEntry{gen: gen, read: time.Now()}
	r.core.respMu.Unlock()
	return nil
}

type genEntry struct {
	gen  string
	read time.Time
}

const respPrefix = "graft:resp:"

func genKey(id string) string { return respPrefix + "gen:" + id }

func newGen() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// responseStore returns the configured store, creating the default one.
func (c *routerCore) responseStore() ResponseStore {
	c.respMu.Lock()
	defer c.respMu.Unlock()
	if c.respStore == nil {
		c.respStore = newMemoryResponses(10_000)
		c.respGens = map[string]genEntry{}
	}
	return c.respStore
}

// generation returns the endpoint's current cache generation, re-read from
// the store at most once a second.
func (c *routerCore) generation(ctx context.Context, store ResponseStore, id string) (string, error) {
	c.respMu.Lock()
	e, ok := c.respGens[id]
	c.respMu.Unlock()
	if ok && time.Since(e.read) < time.Second {
		return e.gen, nil
	}
	b, found, err := store.Get(ctx, genKey(id))
	if err != nil {
		return "", err
	}
	gen := "0"
	if found {
		gen = string(b)
	}
	c.respMu.Lock()
	c.respGens[id] = genEntry{gen: gen, read: time.Now()}
	c.respMu.Unlock()
	return gen, nil
}

// cacheKey is the key of one request's cached response.
func cacheKey(id, gen string, spec *CacheSpec, perCaller bool, req *http.Request) string {
	h := sha256.New()
	write := func(parts ...string) {
		for _, p := range parts {
			h.Write([]byte(strconv.Itoa(len(p))))
			h.Write([]byte{':'})
			h.Write([]byte(p))
		}
	}
	q := req.URL.Query() // Encode sorts the keys
	write(req.URL.Path, q.Encode(), graft.TenantFrom(req.Context()))
	if perCaller {
		if idn, ok := graft.IdentityFrom(req.Context()); ok {
			write("id", idn.Source, idn.Subject)
		} else {
			write("anonymous")
		}
	}
	vary := append([]string(nil), spec.vary...)
	sort.Strings(vary)
	for _, v := range vary {
		write(strings.ToLower(v), strings.Join(req.Header.Values(v), ","))
	}
	return respPrefix + id + ":" + gen + ":" + hex.EncodeToString(h.Sum(nil))
}

// respCache serves one endpoint's cached results, running the handler once
// for concurrent misses of the same key.
type respCache[Res any] struct {
	core      *routerCore
	id        string
	spec      *CacheSpec
	perCaller bool

	mu       sync.Mutex
	inflight map[string]*flight[Res]
}

type flight[Res any] struct {
	done chan struct{}
	out  Res
	err  error
}

// get returns the cached result of req, or runs fn, caches a success and
// returns it. hit reports a cache hit. Errors from the store are not the
// request's: they are treated as a miss.
func (rc *respCache[Res]) get(ctx context.Context, req *http.Request, fn func() (Res, error)) (out Res, hit bool, err error) {
	store := rc.core.responseStore()
	gen, gerr := rc.core.generation(ctx, store, rc.id)
	if gerr != nil {
		out, err = fn()
		return out, false, err
	}
	key := cacheKey(rc.id, gen, rc.spec, rc.perCaller, req)
	if b, found, err := store.Get(ctx, key); err == nil && found {
		if json.Unmarshal(b, &out) == nil {
			return out, true, nil
		}
	}
	rc.mu.Lock()
	if f, ok := rc.inflight[key]; ok {
		rc.mu.Unlock()
		select {
		case <-f.done:
			return f.out, f.err == nil, f.err
		case <-ctx.Done():
			var zero Res
			return zero, false, ctx.Err()
		}
	}
	f := &flight[Res]{done: make(chan struct{})}
	if rc.inflight == nil {
		rc.inflight = map[string]*flight[Res]{}
	}
	rc.inflight[key] = f
	rc.mu.Unlock()
	defer func() {
		rc.mu.Lock()
		delete(rc.inflight, key)
		rc.mu.Unlock()
		close(f.done)
	}()
	f.out, f.err = fn()
	if f.err == nil {
		if b, err := json.Marshal(f.out); err == nil {
			_ = store.Set(context.WithoutCancel(ctx), key, b, rc.spec.TTL)
		}
	}
	return f.out, false, f.err
}

// memoryResponses is the default store: in process, bounded, expiring.
type memoryResponses struct {
	mu  sync.Mutex
	max int
	m   map[string]memResp
}

type memResp struct {
	v       []byte
	expires time.Time // zero: never
}

func newMemoryResponses(max int) *memoryResponses {
	return &memoryResponses{max: max, m: map[string]memResp{}}
}

func (s *memoryResponses) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok || (!e.expires.IsZero() && time.Now().After(e.expires)) {
		return nil, false, nil
	}
	return e.v, true, nil
}

func (s *memoryResponses) Set(_ context.Context, key string, v []byte, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; !ok && len(s.m) >= s.max {
		now := time.Now()
		for k, e := range s.m { // drop expired entries, else any one
			if !e.expires.IsZero() && now.After(e.expires) {
				delete(s.m, k)
			}
		}
		for k := range s.m {
			if len(s.m) < s.max {
				break
			}
			delete(s.m, k)
		}
	}
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}
	s.m[key] = memResp{v: append([]byte(nil), v...), expires: exp}
	return nil
}

func (s *memoryResponses) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
	return nil
}
