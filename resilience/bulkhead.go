package resilience

import (
	"context"
	"sync/atomic"
	"time"
)

// BulkheadConfig configures a Bulkhead.
type BulkheadConfig struct {
	Name string
	// MaxConcurrent is how many calls may run at once.
	MaxConcurrent int
	// MaxWait is how long a call may wait for a slot (0: fail at once).
	MaxWait time.Duration
	// MaxQueue bounds how many calls may wait (0: no bound beyond MaxWait).
	MaxQueue int
}

// Bulkhead isolates a dependency: at most MaxConcurrent calls run at once, so
// a slow dependency can exhaust its own slots but not every goroutine and
// connection the process has.
type Bulkhead struct {
	cfg   BulkheadConfig
	slots chan struct{}

	waiting  atomic.Int64
	rejected atomic.Uint64
}

// NewBulkhead returns a bulkhead (MaxConcurrent below 1 becomes 1).
func NewBulkhead(cfg BulkheadConfig) *Bulkhead {
	cfg.MaxConcurrent = max(cfg.MaxConcurrent, 1)
	return &Bulkhead{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrent)}
}

// Name returns the configured name.
func (b *Bulkhead) Name() string { return b.cfg.Name }

// Acquire takes a slot, waiting up to MaxWait. The returned function releases
// it and must be called exactly once. The error is ErrBulkheadFull, or the
// context's error if it ended first.
func (b *Bulkhead) Acquire(ctx context.Context) (release func(), err error) {
	select {
	case b.slots <- struct{}{}:
		return b.release, nil
	default:
	}
	if b.cfg.MaxWait <= 0 {
		b.rejected.Add(1)
		return nil, ErrBulkheadFull.With("bulkhead", b.cfg.Name)
	}
	// Take a queue place only if one is free, atomically: a check followed by
	// an increment lets concurrent callers overshoot MaxQueue, and an
	// increment backed out afterwards makes Waiting overshoot for a moment.
	for {
		n := b.waiting.Load()
		if b.cfg.MaxQueue > 0 && n >= int64(b.cfg.MaxQueue) {
			b.rejected.Add(1)
			return nil, ErrBulkheadFull.With("bulkhead", b.cfg.Name)
		}
		if b.waiting.CompareAndSwap(n, n+1) {
			break
		}
	}
	defer b.waiting.Add(-1)
	t := time.NewTimer(b.cfg.MaxWait)
	defer t.Stop()
	select {
	case b.slots <- struct{}{}:
		return b.release, nil
	case <-t.C:
		b.rejected.Add(1)
		return nil, ErrBulkheadFull.With("bulkhead", b.cfg.Name)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Bulkhead) release() { <-b.slots }

// InFlight is how many calls hold a slot.
func (b *Bulkhead) InFlight() int { return len(b.slots) }

// Waiting is how many calls are queued for a slot.
func (b *Bulkhead) Waiting() int { return int(b.waiting.Load()) }

// Rejected is how many calls were turned away.
func (b *Bulkhead) Rejected() uint64 { return b.rejected.Load() }

// UseBulkhead is the policy form of a Bulkhead.
func UseBulkhead[T any](b *Bulkhead) Policy[T] {
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		release, err := b.Acquire(ctx)
		if err != nil {
			var zero T
			return zero, err
		}
		defer release()
		return fn(ctx)
	})
}

// UseBreaker is the policy form of a Breaker: calls are rejected with
// ErrCircuitOpen while it is open, and the outcome of every other call is
// recorded. A cancelled call is no verdict on the dependency and is not counted;
// neither are errors marked Permanent (a 404 is not an outage).
func UseBreaker[T any](b *Breaker) Policy[T] {
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		permit, ok := b.Allow()
		if !ok {
			var zero T
			return zero, ErrCircuitOpen.With("breaker", b.Name())
		}
		v, err := fn(ctx)
		switch {
		case err == nil || IsPermanent(err):
			permit.Record(true)
		case ctx.Err() != nil:
			permit.Release()
		default:
			permit.Record(false)
		}
		return v, err
	})
}
