package cache

import (
	"context"
	"log/slog"
)

// failOpen makes a cache over a shared store behave as an optimisation: a
// store failure on Get, Set or Delete is logged and treated as a miss (or a
// no-op) instead of being returned. GetOrLoad already degrades to the loader.
type failOpen[K comparable, V any] struct {
	inner Cache[K, V]
	name  string
	log   *slog.Logger
}

func (c failOpen[K, V]) Get(ctx context.Context, key K) (V, bool, error) {
	v, ok, err := c.inner.Get(ctx, key)
	if err != nil {
		if !skippedBackend(err) {
			c.log.WarnContext(ctx, "cache unavailable, treating as a miss", "cache", c.name, "error", err)
		}
		var zero V
		return zero, false, nil
	}
	return v, ok, nil
}

func (c failOpen[K, V]) Set(ctx context.Context, key K, value V, opts ...CallOption) error {
	if err := c.inner.Set(ctx, key, value, opts...); err != nil && !skippedBackend(err) {
		c.log.WarnContext(ctx, "cache write failed, continuing without it", "cache", c.name, "error", err)
	}
	return nil
}

func (c failOpen[K, V]) Delete(ctx context.Context, key K) error {
	// Logged even while the backend is skipped: a missed invalidation can
	// serve stale data, which someone may need to know about.
	if err := c.inner.Delete(ctx, key); err != nil {
		c.log.WarnContext(ctx, "cache invalidation failed, the entry may be stale until it expires", "cache", c.name, "error", err)
	}
	return nil
}

func (c failOpen[K, V]) GetOrLoad(ctx context.Context, key K, load func(context.Context) (V, error), opts ...CallOption) (V, error) {
	return c.inner.GetOrLoad(ctx, key, load, opts...)
}
