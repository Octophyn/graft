package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Store is the byte-level interface a shared cache backend implements. A Redis
// adapter is three small methods; MemoryStore is the in-process fake for tests
// and local development.
type Store interface {
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	// Set stores value; a zero ttl means no expiry.
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}

// Codec turns values into bytes for a Store.
type Codec[V any] interface {
	Encode(V) ([]byte, error)
	Decode([]byte) (V, error)
}

// JSONCodec encodes values as JSON.
type JSONCodec[V any] struct{}

func (JSONCodec[V]) Encode(v V) ([]byte, error) { return json.Marshal(v) }
func (JSONCodec[V]) Decode(b []byte) (V, error) {
	var v V
	err := json.Unmarshal(b, &v)
	return v, err
}

// Remote is a Cache backed by a shared Store. The cache is an optimisation, so
// store failures degrade: GetOrLoad falls through to the loader (and counts a
// store error) rather than failing the request. Get and Set report errors so
// callers that care can see them.
type Remote[K comparable, V any] struct {
	store  Store
	codec  Codec[V]
	prefix string
	key    func(K) string
	o      options
	log    *slog.Logger
	strict bool
	flight *flight[K, V]

	hits, misses, loads, loadErrors, storeErrors atomic.Uint64
}

// RemoteOption customises NewRemote.
type RemoteOption[K comparable] func(*remoteConfig[K])

type remoteConfig[K comparable] struct {
	codecSet bool
	key      func(K) string
	log      *slog.Logger
	strict   bool
}

// Strict makes GetOrLoad return a store read failure instead of falling
// through to the loader. Use it when serving without the cache is worse than
// failing (the "fail_closed" error mode of the cache manager).
func Strict[K comparable]() RemoteOption[K] {
	return func(c *remoteConfig[K]) { c.strict = true }
}

// KeyFunc sets how keys become store keys (default: fmt.Sprint).
func KeyFunc[K comparable](f func(K) string) RemoteOption[K] {
	return func(c *remoteConfig[K]) { c.key = f }
}

// WithLogger sets the logger for degraded-store warnings.
func WithLogger[K comparable](l *slog.Logger) RemoteOption[K] {
	return func(c *remoteConfig[K]) { c.log = l }
}

// storeWriteTimeout bounds the write-back of a loaded value.
const storeWriteTimeout = 5 * time.Second

// NewRemote creates a cache over store. Keys are stored as "<name>:<key>", so
// several caches can share one store; the name may not contain ':' (cache
// "users" key "1:2" and cache "users:1" key "2" would share a store key). It
// panics on such a name. codec nil means JSON.
func NewRemote[K comparable, V any](r *Registry, name string, store Store, codec Codec[V], ropts []RemoteOption[K], opts ...Option) *Remote[K, V] {
	if name == "" || strings.Contains(name, ":") {
		panic(fmt.Sprintf("cache: remote cache name %q must be non-empty and contain no ':'", name))
	}
	var rc remoteConfig[K]
	for _, o := range ropts {
		o(&rc)
	}
	if rc.key == nil {
		rc.key = func(k K) string { return fmt.Sprint(k) }
	}
	if rc.log == nil {
		rc.log = slog.Default()
	}
	if codec == nil {
		codec = JSONCodec[V]{}
	}
	c := &Remote[K, V]{store: store, codec: codec, prefix: name + ":", key: rc.key, o: newOptions(r, opts), log: rc.log, strict: rc.strict, flight: newFlight[K, V]()}
	if r != nil {
		r.Track(name, c.Stats)
	}
	return c
}

func (c *Remote[K, V]) k(key K) string { return c.prefix + c.key(key) }

// Get implements Cache. A store failure is returned as an error.
func (c *Remote[K, V]) Get(ctx context.Context, key K) (V, bool, error) {
	var zero V
	b, ok, err := c.store.Get(ctx, c.k(key))
	if err != nil {
		c.storeErrors.Add(1)
		return zero, false, err
	}
	if !ok {
		c.misses.Add(1)
		return zero, false, nil
	}
	v, err := c.codec.Decode(b)
	if err != nil { // undecodable (schema change): treat as a miss and drop it
		c.misses.Add(1)
		_ = c.store.Delete(ctx, c.k(key))
		return zero, false, nil
	}
	c.hits.Add(1)
	return v, true, nil
}

// Set implements Cache.
func (c *Remote[K, V]) Set(ctx context.Context, key K, value V, opts ...CallOption) error {
	c.flight.invalidate(key)
	return c.write(ctx, key, value, opts)
}

// write stores without touching in-flight loads (used by the loader itself).
func (c *Remote[K, V]) write(ctx context.Context, key K, value V, opts []CallOption) error {
	b, err := c.codec.Encode(value)
	if err != nil {
		return fmt.Errorf("cache: encoding value: %w", err)
	}
	co := resolve(opts)
	now := c.o.clock()
	exp := c.o.expiry(co, now, rand.Float64)
	var ttl time.Duration // zero: no expiry, for the Store
	if !exp.IsZero() {
		if ttl = exp.Sub(now); ttl <= 0 {
			return nil // already expired: storing it with ttl 0 would keep it for ever
		}
	}
	if err := c.store.Set(ctx, c.k(key), b, ttl); err != nil {
		c.storeErrors.Add(1)
		return err
	}
	return nil
}

// Delete implements Cache.
func (c *Remote[K, V]) Delete(ctx context.Context, key K) error {
	c.flight.invalidate(key)
	if err := c.store.Delete(ctx, c.k(key)); err != nil {
		c.storeErrors.Add(1)
		return err
	}
	return nil
}

// GetOrLoad implements Cache. Store problems never fail the call: the loader
// result is returned even if it could not be cached.
func (c *Remote[K, V]) GetOrLoad(ctx context.Context, key K, load func(context.Context) (V, error), opts ...CallOption) (V, error) {
	if v, ok, err := c.Get(ctx, key); ok {
		return v, nil
	} else if err != nil {
		if c.strict {
			var zero V
			return zero, err
		}
		if !skippedBackend(err) {
			c.log.WarnContext(ctx, "cache store unavailable, loading directly", "key", c.k(key), "error", err)
		}
	}
	return c.flight.do(ctx, key, c.o.loadTimeout, load,
		func(v V) {
			// Bounded: the write-back holds this key's in-flight lock, which a
			// Set or Delete of the key waits for.
			wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWriteTimeout)
			defer cancel()
			if err := c.write(wctx, key, v, opts); err != nil && !skippedBackend(err) {
				c.log.WarnContext(ctx, "cache store write failed", "key", c.k(key), "error", err)
			}
		},
		func(err error) {
			c.loads.Add(1)
			if err != nil {
				c.loadErrors.Add(1)
			}
		})
}

// Stats returns a snapshot (Entries is unknown for a remote store).
func (c *Remote[K, V]) Stats() Stats {
	return Stats{Hits: c.hits.Load(), Misses: c.misses.Load(), Loads: c.loads.Load(), LoadErrors: c.loadErrors.Load(), StoreErrors: c.storeErrors.Load()}
}

// MemoryStore is an in-process Store, for tests and local development where no
// shared cache is running. It honours TTLs.
type MemoryStore struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[string]memItem
}

type memItem struct {
	val []byte
	exp time.Time
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore { return &MemoryStore{now: time.Now, m: map[string]memItem{}} }

func (s *MemoryStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.m[key]
	if !ok || (!it.exp.IsZero() && !s.now().Before(it.exp)) {
		delete(s.m, key)
		return nil, false, nil
	}
	return append([]byte(nil), it.val...), true, nil
}

func (s *MemoryStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	it := memItem{val: append([]byte(nil), value...)}
	if ttl > 0 {
		it.exp = s.now().Add(ttl)
	}
	s.m[key] = it
	return nil
}

func (s *MemoryStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
	return nil
}

// Keys lists the stored keys (tests).
func (s *MemoryStore) Keys(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}
