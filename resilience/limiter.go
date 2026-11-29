package resilience

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Limiter is a token-bucket rate limiter: Rate tokens a second, up to Burst
// held at once.
type Limiter struct {
	name  string
	rate  float64
	burst float64
	now   func() time.Time

	mu     sync.Mutex
	tokens float64
	last   time.Time

	allowed, rejected atomic.Uint64
}

// NewLimiter returns a limiter that starts full. rate is tokens per second.
func NewLimiter(name string, rate float64, burst int) *Limiter {
	b := float64(max(burst, 1))
	return &Limiter{name: name, rate: rate, burst: b, tokens: b, now: time.Now}
}

// Name returns the limiter's name.
func (l *Limiter) Name() string { return l.name }

// SetClock replaces the time source, for tests.
func (l *Limiter) SetClock(now func() time.Time) {
	l.mu.Lock()
	l.now, l.last = now, time.Time{}
	l.mu.Unlock()
}

func (l *Limiter) refill() {
	now := l.now()
	if !l.last.IsZero() {
		l.tokens = math.Min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
}

// Allow takes a token if one is available.
func (l *Limiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill()
	if l.tokens >= 1 {
		l.tokens--
		l.allowed.Add(1)
		return true
	}
	l.rejected.Add(1)
	return false
}

// Wait blocks until a token is available or ctx ends. It fails at once, without
// waiting, if the context's deadline is sooner than the token would arrive.
func (l *Limiter) Wait(ctx context.Context) error {
	l.mu.Lock()
	l.refill()
	l.tokens--
	var delay time.Duration
	if l.tokens < 0 && l.rate > 0 {
		delay = time.Duration(-l.tokens / l.rate * float64(time.Second))
	} else if l.tokens < 0 {
		delay = time.Hour * 24 * 365
	}
	if dl, ok := ctx.Deadline(); ok && l.tokens < 0 && time.Until(dl) < delay {
		l.tokens++ // give the token back: we are not going to use it
		l.mu.Unlock()
		l.rejected.Add(1)
		return ErrRateLimited.With("limiter", l.name)
	}
	l.mu.Unlock()
	l.allowed.Add(1)
	if delay <= 0 {
		return nil
	}
	if err := sleepCtx(ctx, delay); err != nil {
		l.mu.Lock()
		l.tokens++
		l.mu.Unlock()
		return err
	}
	return nil
}

// RetryAfter estimates how long until a token is available.
func (l *Limiter) RetryAfter() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refill()
	if l.tokens >= 1 || l.rate <= 0 {
		return 0
	}
	return time.Duration((1 - l.tokens) / l.rate * float64(time.Second))
}

// Allowed and Rejected count decisions.
func (l *Limiter) Allowed() uint64  { return l.allowed.Load() }
func (l *Limiter) Rejected() uint64 { return l.rejected.Load() }

// UseLimiter is the policy form of a Limiter: with wait the call blocks for a
// token, otherwise it fails with ErrRateLimited.
func UseLimiter[T any](l *Limiter, wait bool) Policy[T] {
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		var zero T
		if wait {
			if err := l.Wait(ctx); err != nil {
				return zero, err
			}
		} else if !l.Allow() {
			return zero, ErrRateLimited.With("limiter", l.name)
		}
		return fn(ctx)
	})
}
