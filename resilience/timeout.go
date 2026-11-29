package resilience

import (
	"context"
	"errors"
	"time"
)

// Timeout bounds fn with a deadline. When the deadline passes before the
// caller's own, the error is ErrTimeout (which still matches
// context.DeadlineExceeded). The deadline is cooperative: fn must honour its
// context, as database/sql, net/http and gRPC calls do.
func Timeout[T any](d time.Duration) Policy[T] {
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		if d <= 0 {
			return fn(ctx)
		}
		tctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		v, err := fn(tctx)
		if err != nil && ctx.Err() == nil && tctx.Err() != nil && errors.Is(err, context.DeadlineExceeded) {
			return v, ErrTimeout.Wrap(err).With("timeout", d.String())
		}
		return v, err
	})
}

// Fallback returns fn's result when it succeeds and otherwise whatever
// onError returns, which can be a cached or default value, or an error of its
// own. It is not used when the caller itself gave up (its context ended).
func Fallback[T any](onError func(ctx context.Context, err error) (T, error)) Policy[T] {
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		v, err := fn(ctx)
		if err == nil || ctx.Err() != nil {
			return v, err
		}
		return onError(ctx, err)
	})
}
