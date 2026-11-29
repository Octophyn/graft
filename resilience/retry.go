package resilience

import (
	"context"
	"math"
	"math/rand/v2"
	"time"
)

// BackoffConfig is exponential backoff with jitter: Base * 2^attempt, capped
// at Max, spread by +-Jitter so clients that failed together do not retry
// together.
type BackoffConfig struct {
	Base   time.Duration // default 100ms
	Max    time.Duration // default 5s
	Jitter float64       // 0-1, default 0.2
	// Rand replaces the random source (returns [0,1)), for tests.
	Rand func() float64
}

// Delay is the wait before retry number attempt (0 is the first retry).
func (b BackoffConfig) Delay(attempt int) time.Duration {
	if b.Base <= 0 {
		b.Base = 100 * time.Millisecond
	}
	if b.Max <= 0 {
		b.Max = 5 * time.Second
	}
	if b.Jitter <= 0 {
		b.Jitter = 0.2
	}
	if b.Rand == nil {
		b.Rand = rand.Float64
	}
	d := time.Duration(float64(b.Base) * math.Pow(2, float64(min(max(attempt, 0), 30))))
	d = min(d, b.Max)
	return d + time.Duration((b.Rand()*2*b.Jitter-b.Jitter)*float64(d))
}

// RetryConfig configures Retry.
type RetryConfig struct {
	// MaxRetries is how many times to retry after the first attempt.
	MaxRetries int
	Backoff    BackoffConfig
	// Budget, shared by all callers of one dependency, caps retries as a
	// fraction of traffic (nil: no cap beyond MaxRetries).
	Budget *RetryBudget
	// Retryable decides whether an error is worth retrying (default
	// DefaultRetryable).
	Retryable func(error) bool
	// Hint returns how long the dependency asked callers to wait (a Retry-After
	// header, say); the policy waits at least that long, up to Max.
	Hint func(error) time.Duration
	// OnRetry observes each retry, for logging and metrics.
	OnRetry func(attempt int, err error, wait time.Duration)
	// Sleep replaces the wait, for tests.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Retry repeats a failed call with backoff, up to MaxRetries times. It stops
// early when the error is not retryable, the retry budget is spent, or waiting
// would outlast the caller's deadline.
func Retry[T any](cfg RetryConfig) Policy[T] {
	if cfg.Retryable == nil {
		cfg.Retryable = DefaultRetryable
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		cfg.Budget.Deposit()
		for attempt := 0; ; attempt++ {
			v, err := fn(ctx)
			if err == nil || attempt >= cfg.MaxRetries || ctx.Err() != nil || !cfg.Retryable(err) {
				return v, err
			}
			if !cfg.Budget.Withdraw() {
				return v, err
			}
			wait := cfg.Backoff.Delay(attempt)
			if cfg.Hint != nil {
				if h := cfg.Hint(err); h > wait {
					wait = min(h, 30*time.Second) // never trust a dependency to park us for long
				}
			}
			if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
				return v, err // waiting would outlast the caller's deadline
			}
			if cfg.OnRetry != nil {
				cfg.OnRetry(attempt+1, err, wait)
			}
			if serr := cfg.Sleep(ctx, wait); serr != nil {
				return v, err
			}
		}
	})
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
