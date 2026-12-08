package integration

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/db/lock"
)

// Several instances (each its own pool) contend for one lock on the real
// database: never two holders at once, and the fencing token only grows.
func TestLockOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		var lockers []*lock.Locker
		for range 3 {
			l, err := lock.New(e.open(t, dsn, db.MigrationSet{}), lock.Config{AutoMigrate: true}, quiet)
			if err != nil {
				t.Fatal(err)
			}
			lockers = append(lockers, l)
		}
		var inside, runs atomic.Int32
		var mu sync.Mutex
		var lastFence int64
		var wg sync.WaitGroup
		deadline := time.Now().Add(3 * time.Second)
		for i := range 12 {
			wg.Add(1)
			go func(l *lock.Locker) {
				defer wg.Done()
				for time.Now().Before(deadline) {
					err := l.Do(ctx, "it-critical", time.Second, func(context.Context, int64) error { return nil })
					if err != nil && !errors.Is(err, lock.ErrHeld) {
						t.Error(err)
						return
					}
					lk, err := l.TryAcquire(ctx, "it-critical", time.Second)
					if errors.Is(err, lock.ErrHeld) {
						continue
					}
					if err != nil {
						t.Error(err)
						return
					}
					if n := inside.Add(1); n != 1 {
						t.Errorf("%d holders at once", n)
					}
					mu.Lock()
					if lk.Fence() <= lastFence {
						t.Errorf("fence %d after %d", lk.Fence(), lastFence)
					}
					lastFence = lk.Fence()
					mu.Unlock()
					runs.Add(1)
					time.Sleep(time.Millisecond)
					inside.Add(-1)
					if err := lk.Release(ctx); err != nil {
						t.Error(err)
					}
				}
			}(lockers[i%len(lockers)])
		}
		wg.Wait()
		if runs.Load() < 10 {
			t.Fatalf("only %d acquisitions in 3s", runs.Load())
		}

		// An instance that dies (its pool gone, so it never renews or releases)
		// loses the lock when it expires, and another takes it over.
		deadDB := e.open(t, dsn, db.MigrationSet{})
		dead, err := lock.New(deadDB, lock.Config{AutoMigrate: true}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		a, err := dead.TryAcquire(ctx, "it-abandoned", 600*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lockers[1].TryAcquire(ctx, "it-abandoned", time.Second); !errors.Is(err, lock.ErrHeld) {
			t.Fatalf("held: %v", err)
		}
		_ = deadDB.Stop(ctx)
		select {
		case <-a.Lost():
		case <-time.After(3 * time.Second):
			t.Fatal("the dead instance did not notice it lost the lock")
		}
		var b *lock.Lock
		waitUntil := time.Now().Add(3 * time.Second)
		for {
			b, err = lockers[1].TryAcquire(ctx, "it-abandoned", time.Second)
			if err == nil {
				break
			}
			if !errors.Is(err, lock.ErrHeld) || time.Now().After(waitUntil) {
				t.Fatalf("expired lock not taken over: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		defer b.Release(ctx)
		if b.Fence() <= a.Fence() {
			t.Fatalf("fence %d after %d", b.Fence(), a.Fence())
		}
	})
}
