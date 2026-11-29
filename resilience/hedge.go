package resilience

import (
	"context"
	"errors"
	"time"
)

// HedgeConfig configures Hedge.
type HedgeConfig struct {
	// Delay is how long to wait for the first attempt before starting another.
	// Set it near the dependency's p95 latency, so only the slow tail is hedged.
	Delay time.Duration
	// Extra is how many additional attempts may be started (default 1).
	Extra int
}

// Hedge cuts tail latency: if the call has not answered within Delay, it
// starts another attempt in parallel, and uses whichever succeeds first, then
// cancels the rest. A failed attempt starts the next one immediately. Only use
// it for calls that are safe to run twice (idempotent reads), and expect up to
// 1+Extra times the load on the slow tail.
//
// Attempts must honour their context so the losers stop promptly.
func Hedge[T any](cfg HedgeConfig) Policy[T] {
	if cfg.Extra <= 0 {
		cfg.Extra = 1
	}
	type result struct {
		v   T
		err error
	}
	return PolicyFunc[T](func(ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
		hctx, cancel := context.WithCancel(ctx)
		defer cancel()
		results := make(chan result, cfg.Extra+1) // buffered: losers never block
		launched, finished := 0, 0
		launch := func() {
			launched++
			go func() {
				v, err := fn(hctx)
				results <- result{v, err}
			}()
		}
		launch()
		timer := time.NewTimer(cfg.Delay)
		defer timer.Stop()
		var errs []error
		for {
			select {
			case r := <-results:
				finished++
				if r.err == nil {
					return r.v, nil
				}
				errs = append(errs, r.err)
				if launched <= cfg.Extra {
					launch() // the attempt failed: do not wait for the delay
					resetTimer(timer, cfg.Delay)
				} else if finished == launched {
					var zero T
					return zero, errors.Join(errs...)
				}
			case <-timer.C:
				if launched <= cfg.Extra {
					launch()
					timer.Reset(cfg.Delay)
				}
			case <-ctx.Done():
				var zero T
				return zero, ctx.Err()
			}
		}
	})
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}
