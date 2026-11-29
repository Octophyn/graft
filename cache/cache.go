// Package cache provides typed caches for Graft applications: an in-process
// sharded LRU with TTLs, a pluggable remote store (Redis and the like), a
// two-level combination of both, and stampede protection built into
// GetOrLoad: when many callers miss the same key at once, one loads and the
// rest wait for its answer.
//
//	users := cache.NewMemory[int, User](reg, "users", cache.TTL(5*time.Minute), cache.MaxEntries(10_000))
//	u, err := users.GetOrLoad(ctx, id, func(ctx context.Context) (User, error) { return repo.FindByID(ctx, id) })
//
// Cached values are shared, not copied: do not mutate a value (or what it
// points to) after caching it.
package cache

import (
	"context"
	"time"
)

// Cache is a typed key/value cache.
type Cache[K comparable, V any] interface {
	// Get returns the value and whether it was present.
	Get(ctx context.Context, key K) (V, bool, error)
	// Set stores a value. The TTL is the cache's default unless WithTTL is given.
	Set(ctx context.Context, key K, value V, opts ...CallOption) error
	// Delete removes a key. A load already in flight for it will not store its
	// (possibly stale) result.
	Delete(ctx context.Context, key K) error
	// GetOrLoad returns the cached value, or calls load to produce and cache it.
	// Concurrent callers for one key share a single load. Load errors are
	// returned to every waiting caller and are not cached.
	GetOrLoad(ctx context.Context, key K, load func(ctx context.Context) (V, error), opts ...CallOption) (V, error)
}

// Stats is a snapshot of cache counters.
type Stats struct {
	Hits, Misses      uint64
	Loads, LoadErrors uint64 // loader calls, and how many failed
	Evictions         uint64 // dropped to stay within MaxEntries
	Expirations       uint64 // dropped because their TTL passed
	StoreErrors       uint64 // remote store failures (degraded to misses)
	Entries           int
}

// HitRatio is hits/(hits+misses), or 0 with no traffic.
func (s Stats) HitRatio() float64 {
	if t := s.Hits + s.Misses; t > 0 {
		return float64(s.Hits) / float64(t)
	}
	return 0
}

// Option configures a cache at construction.
type Option func(*options)

type options struct {
	ttl         time.Duration
	noExpiry    bool
	maxEntries  int
	shards      int
	jitter      float64
	loadTimeout time.Duration
	clock       func() time.Time
}

// TTL sets the default time-to-live.
func TTL(d time.Duration) Option { return func(o *options) { o.ttl, o.noExpiry = d, false } }

// NoExpiry makes entries live until evicted or deleted.
func NoExpiry() Option { return func(o *options) { o.noExpiry = true } }

// MaxEntries bounds the cache; the least recently used entry is evicted first.
// Zero or less means the registry's default (cache.max_entries, 10,000): an
// in-process cache is never unbounded.
func MaxEntries(n int) Option { return func(o *options) { o.maxEntries = n } }

// Shards sets the lock-sharding factor (rounded up to a power of two).
func Shards(n int) Option { return func(o *options) { o.shards = n } }

// Jitter spreads expiry by up to ±fraction of the TTL (0.1 = ±10%), so keys
// cached together do not all expire, and reload, in the same instant.
func Jitter(fraction float64) Option { return func(o *options) { o.jitter = fraction } }

// LoadTimeout bounds each loader call (default 30s). The loader runs detached
// from any single caller's cancellation, so one impatient caller cannot fail
// the callers waiting on the same load.
func LoadTimeout(d time.Duration) Option { return func(o *options) { o.loadTimeout = d } }

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(o *options) { o.clock = now } }

// CallOption customises one Set or GetOrLoad.
type CallOption func(*callOptions)

type callOptions struct {
	ttl      time.Duration
	hasTTL   bool
	noExpiry bool
}

// WithTTL overrides the TTL for this call.
func WithTTL(d time.Duration) CallOption {
	return func(c *callOptions) { c.ttl, c.hasTTL = d, true }
}

// WithNoExpiry stores this entry without expiry.
func WithNoExpiry() CallOption { return func(c *callOptions) { c.noExpiry = true } }

func resolve(opts []CallOption) callOptions {
	var c callOptions
	for _, o := range opts {
		o(&c)
	}
	return c
}

const (
	defaultTTL         = 5 * time.Minute
	defaultMaxEntries  = 10_000
	defaultLoadTimeout = 30 * time.Second
)

func newOptions(r *Registry, opts []Option) options {
	o := options{ttl: defaultTTL, maxEntries: defaultMaxEntries, loadTimeout: defaultLoadTimeout, clock: time.Now}
	if r != nil {
		o.ttl, o.maxEntries = r.cfg.DefaultTTL, r.cfg.MaxEntries
	}
	for _, opt := range opts {
		opt(&o)
	}
	if o.maxEntries <= 0 {
		o.maxEntries = defaultMaxEntries
		if r != nil && r.cfg.MaxEntries > 0 {
			o.maxEntries = r.cfg.MaxEntries
		}
	}
	if o.shards <= 0 {
		o.shards = 16
	}
	return o
}

// expiry computes an entry's absolute expiry (zero = never).
func (o *options) expiry(c callOptions, now time.Time, rnd func() float64) time.Time {
	if c.noExpiry || (o.noExpiry && !c.hasTTL) {
		return time.Time{}
	}
	ttl := o.ttl
	if c.hasTTL {
		ttl = c.ttl
	}
	if ttl <= 0 {
		return time.Time{}
	}
	if o.jitter > 0 {
		ttl += time.Duration((rnd()*2 - 1) * o.jitter * float64(ttl))
	}
	return now.Add(ttl)
}
