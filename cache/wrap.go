package cache

import "context"

// Wrap returns a cached version of fn, keyed by its argument. Concurrent calls
// with the same argument share one execution of fn, errors are not cached.
//
//	findUser := cache.Wrap(repo.FindByID, userCache)
//	u, err := findUser(ctx, 42)
func Wrap[K comparable, V any](fn func(ctx context.Context, key K) (V, error), c Cache[K, V], opts ...CallOption) func(ctx context.Context, key K) (V, error) {
	return func(ctx context.Context, key K) (V, error) {
		return c.GetOrLoad(ctx, key, func(ctx context.Context) (V, error) { return fn(ctx, key) }, opts...)
	}
}
