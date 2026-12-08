package integration

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/jobs"
)

var slowPoll = jobs.Define[int]("it.slowpoll", jobs.DefaultMaxAttempts(1))

// Three instances run a FixedDelay schedule and two workers serve it on the
// real database: runs never overlap, and each starts at least the delay after
// the previous one finished.
func TestJobsFixedDelayAcrossInstances(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		type span struct{ start, end time.Time }
		var mu sync.Mutex
		var spans []span
		var inflight atomic.Int32
		for range 2 {
			runWorker(t, q, jobCfg(), func(w *jobs.Worker) {
				slowPoll.Handle(w, func(context.Context, int) error {
					if inflight.Add(1) > 1 {
						t.Error("two runs at once")
					}
					st := time.Now()
					time.Sleep(600 * time.Millisecond)
					inflight.Add(-1)
					mu.Lock()
					spans = append(spans, span{st, time.Now()})
					mu.Unlock()
					return nil
				})
			})
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		for range 3 {
			s := jobs.NewScheduler(q, jobCfg(), quiet)
			if err := jobs.Add(s, "it.slowpoll", jobs.FixedDelay(time.Second), slowPoll, 1); err != nil {
				t.Fatal(err)
			}
			go func() { _ = s.Run(ctx) }()
		}
		eventually(t, "three runs", 15*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(spans) >= 3 })
		cancel()
		mu.Lock()
		defer mu.Unlock()
		for i := 1; i < len(spans); i++ {
			// Clocks of the worker that recorded the finish and of this test are
			// the same machine; allow the database's timestamp rounding.
			if gap := spans[i].start.Sub(spans[i-1].end); gap < 950*time.Millisecond {
				t.Fatalf("run %d started %v after the previous finished", i, gap)
			}
		}
	})
}
