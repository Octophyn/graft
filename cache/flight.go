package cache

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// flight deduplicates concurrent loads of one key. The loader runs once, in
// its own goroutine, detached from any caller's cancellation (but bounded by a
// timeout); callers wait for the result or for their own context to end.
type flight[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*call[V]
}

type call[V any] struct {
	done chan struct{}
	mu   sync.Mutex // guards val, err, invalid, and serialises the store with invalidate
	val  V
	err  error
	// invalid is set when a Set/Delete happened during the load: the loaded
	// value is then not stored.
	invalid bool
}

func newFlight[K comparable, V any]() *flight[K, V] { return &flight[K, V]{calls: map[K]*call[V]{}} }

// invalidate marks an in-flight load for key as stale. Call it BEFORE writing
// the new value: then a load that finishes later cannot overwrite it, and one
// that already stored is simply overwritten by the write.
func (f *flight[K, V]) invalidate(key K) {
	f.mu.Lock()
	c := f.calls[key]
	f.mu.Unlock()
	if c != nil {
		c.mu.Lock() // waits out a store that is already running, then marks the call stale
		c.invalid = true
		c.mu.Unlock()
	}
}

// do returns the result of load for key, sharing one execution among callers.
// store is called with the loaded value if no write intervened. It may be slow
// (a network write): only this call's lock is held meanwhile, never the
// group-wide one.
func (f *flight[K, V]) do(ctx context.Context, key K, timeout time.Duration, load func(context.Context) (V, error),
	store func(V), onLoad func(err error)) (V, error) {

	f.mu.Lock()
	c, running := f.calls[key]
	if !running {
		c = &call[V]{done: make(chan struct{})}
		f.calls[key] = c
		go func() {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			defer cancel()
			var v V
			var err error
			func() {
				defer func() {
					if p := recover(); p != nil {
						err = fmt.Errorf("cache: loader panicked: %v", p)
					}
				}()
				v, err = load(lctx)
			}()
			if onLoad != nil {
				onLoad(err)
			}
			c.mu.Lock()
			c.val, c.err = v, err
			if err == nil && !c.invalid {
				store(v)
			}
			c.mu.Unlock()
			f.mu.Lock()
			delete(f.calls, key)
			f.mu.Unlock()
			close(c.done)
		}()
	}
	f.mu.Unlock()

	select {
	case <-c.done:
		return c.val, c.err
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	}
}
