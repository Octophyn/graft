// Package resilience protects calls to things that can be slow or fail:
// timeouts, retries with backoff and a retry budget, circuit breakers,
// bulkheads, rate limiters, hedged requests, fallbacks, and an adaptive
// concurrency limiter that sheds load before latency collapses.
//
// Policies compose. The first one is the outermost:
//
//	p := resilience.New[User]().
//	    Fallback(func(ctx context.Context, err error) (User, error) { return cachedUser, nil }).
//	    Timeout(2 * time.Second).                  // the whole operation
//	    Retry(resilience.RetryConfig{MaxRetries: 2}).
//	    Breaker(usersBreaker).                     // shared: one per dependency
//	    Bulkhead(usersBulkhead).
//	    Timeout(500 * time.Millisecond).           // each attempt
//	    Policy()
//
//	u, err := p.Execute(ctx, func(ctx context.Context) (User, error) { return client.Get(ctx, id) })
//
// Components that hold state (Breaker, Bulkhead, Limiter, RetryBudget) are
// created once and shared; policies are cheap wrappers around them. The
// Registry adds them to /metrics.
package resilience

import (
	"context"
	"time"
)

// Policy runs fn with some protection.
type Policy[T any] interface {
	Execute(ctx context.Context, fn func(context.Context) (T, error)) (T, error)
}

// PolicyFunc adapts a function to Policy.
type PolicyFunc[T any] func(ctx context.Context, fn func(context.Context) (T, error)) (T, error)

// Execute implements Policy.
func (f PolicyFunc[T]) Execute(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	return f(ctx, fn)
}

// Chain composes policies; the first is the outermost.
func Chain[T any](policies ...Policy[T]) Policy[T] {
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		call := fn
		for i := len(policies) - 1; i >= 0; i-- {
			p, inner := policies[i], call
			call = func(ctx context.Context) (T, error) { return p.Execute(ctx, inner) }
		}
		return call(ctx)
	})
}

// Run is Execute for calls with no result.
func Run(ctx context.Context, p Policy[struct{}], fn func(context.Context) error) error {
	_, err := p.Execute(ctx, func(ctx context.Context) (struct{}, error) { return struct{}{}, fn(ctx) })
	return err
}

// Builder composes a policy fluently; the first call is the outermost layer.
// A Builder is itself a Policy.
type Builder[T any] struct{ layers []Policy[T] }

// New starts a policy for calls returning T (use struct{} for none, with Run).
func New[T any]() *Builder[T] { return &Builder[T]{} }

// With adds any policy as the next layer.
func (b *Builder[T]) With(p Policy[T]) *Builder[T] { b.layers = append(b.layers, p); return b }

// Timeout adds a deadline for everything inside this layer.
func (b *Builder[T]) Timeout(d time.Duration) *Builder[T] { return b.With(Timeout[T](d)) }

// Retry adds retries.
func (b *Builder[T]) Retry(cfg RetryConfig) *Builder[T] { return b.With(Retry[T](cfg)) }

// Breaker adds a circuit breaker.
func (b *Builder[T]) Breaker(br *Breaker) *Builder[T] { return b.With(UseBreaker[T](br)) }

// Bulkhead adds a concurrency limit.
func (b *Builder[T]) Bulkhead(bh *Bulkhead) *Builder[T] { return b.With(UseBulkhead[T](bh)) }

// RateLimit adds a rate limit; with wait the call blocks for a token instead of
// failing with ErrRateLimited.
func (b *Builder[T]) RateLimit(l *Limiter, wait bool) *Builder[T] {
	return b.With(UseLimiter[T](l, wait))
}

// Hedge adds hedged requests (for idempotent, latency-sensitive reads).
func (b *Builder[T]) Hedge(cfg HedgeConfig) *Builder[T] { return b.With(Hedge[T](cfg)) }

// Fallback adds a fallback used when everything inside fails.
func (b *Builder[T]) Fallback(fn func(ctx context.Context, err error) (T, error)) *Builder[T] {
	return b.With(Fallback(fn))
}

// Policy returns the composed policy.
func (b *Builder[T]) Policy() Policy[T] { return Chain(b.layers...) }

// Execute implements Policy.
func (b *Builder[T]) Execute(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	return b.Policy().Execute(ctx, fn)
}
