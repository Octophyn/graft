package cache

import (
	"context"
	"sync/atomic"
	"time"
)

// Tiered layers a fast near cache (L1, usually Memory) over a shared far cache
// (L2, usually Remote): reads try L1 then L2 and promote L2 hits into L1;
// writes and deletes go to both. Concurrent misses share one load.
//
// L1 is per instance, so after another instance updates a key, this instance
// may serve the older value from L1 until its (short) L1 TTL passes. Keep the
// L1 TTL short, or invalidate through your own events, when that matters.
type Tiered[K comparable, V any] struct {
	l1, l2 Cache[K, V]
	l1TTL  time.Duration // 0: L1's default
	flight *flight[K, V]

	hitsL1, hitsL2, misses atomic.Uint64
}

// NewTiered combines two caches. l1TTL, if positive, caps how long promoted and
// loaded values stay in L1.
func NewTiered[K comparable, V any](r *Registry, name string, l1, l2 Cache[K, V], l1TTL time.Duration) *Tiered[K, V] {
	t := &Tiered[K, V]{l1: l1, l2: l2, l1TTL: l1TTL, flight: newFlight[K, V]()}
	if r != nil {
		r.Track(name, t.Stats)
	}
	return t
}

func (t *Tiered[K, V]) l1Opts() []CallOption {
	if t.l1TTL > 0 {
		return []CallOption{WithTTL(t.l1TTL)}
	}
	return nil
}

// l1SetOpts are the options for writing a Set to L1: the caller's TTL, but
// never longer than l1TTL (a long or absent expiry would let this instance
// serve a value other instances have since changed).
func (t *Tiered[K, V]) l1SetOpts(opts []CallOption) []CallOption {
	if t.l1TTL <= 0 {
		return opts
	}
	ttl := t.l1TTL
	if co := resolve(opts); co.hasTTL && co.ttl > 0 && co.ttl < ttl && !co.noExpiry {
		ttl = co.ttl
	}
	return []CallOption{WithTTL(ttl)}
}

// Get implements Cache.
func (t *Tiered[K, V]) Get(ctx context.Context, key K) (V, bool, error) {
	if v, ok, _ := t.l1.Get(ctx, key); ok {
		t.hitsL1.Add(1)
		return v, true, nil
	}
	v, ok, err := t.l2.Get(ctx, key)
	if err != nil || !ok {
		var zero V
		if err == nil {
			t.misses.Add(1)
		}
		return zero, false, err
	}
	t.hitsL2.Add(1)
	_ = t.l1.Set(ctx, key, v, t.l1Opts()...)
	return v, true, nil
}

// Set implements Cache: L2 first (the shared truth), then L1.
func (t *Tiered[K, V]) Set(ctx context.Context, key K, value V, opts ...CallOption) error {
	t.flight.invalidate(key)
	err := t.l2.Set(ctx, key, value, opts...)
	_ = t.l1.Set(ctx, key, value, t.l1SetOpts(opts)...)
	return err
}

// Delete implements Cache.
func (t *Tiered[K, V]) Delete(ctx context.Context, key K) error {
	t.flight.invalidate(key)
	err := t.l2.Delete(ctx, key)
	_ = t.l1.Delete(ctx, key)
	return err
}

// GetOrLoad implements Cache.
func (t *Tiered[K, V]) GetOrLoad(ctx context.Context, key K, load func(context.Context) (V, error), opts ...CallOption) (V, error) {
	if v, ok, _ := t.Get(ctx, key); ok {
		return v, nil
	}
	return t.flight.do(ctx, key, defaultLoadTimeout, func(lctx context.Context) (V, error) {
		// L2's own GetOrLoad also stores into L2 and degrades if the store is down.
		return t.l2.GetOrLoad(lctx, key, load, opts...)
	}, func(v V) {
		_ = t.l1.Set(context.Background(), key, v, t.l1Opts()...)
	}, nil)
}

// Stats reports tier-level counters: Hits are L1+L2 hits.
func (t *Tiered[K, V]) Stats() Stats {
	return Stats{Hits: t.hitsL1.Load() + t.hitsL2.Load(), Misses: t.misses.Load()}
}

// TierHits returns L1 and L2 hit counts separately.
func (t *Tiered[K, V]) TierHits() (l1, l2 uint64) { return t.hitsL1.Load(), t.hitsL2.Load() }
