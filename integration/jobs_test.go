package integration

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/jobs"
)

var greet = jobs.Define[int]("it.greet", jobs.DefaultMaxAttempts(3))

func jobCfg() jobs.Config {
	return jobs.Config{Concurrency: 4, Queues: []string{"default"}, PollInterval: 20 * time.Millisecond, VisibilityTimeout: 10 * time.Second,
		MaxAttempts: 5, AutoMigrate: true, DoneRetention: time.Hour, DeadRetention: time.Hour, Scheduler: true}
}

// jobsDB is a database of engine e in a private schema (Postgres) or database
// (MySQL), so the graft_jobs tables of one test never see another test's rows.
func jobsDB(t *testing.T, e engine) (*db.DB, *jobs.Queue) {
	t.Helper()
	dsn := e.isolated(t, need(t, e.env))
	d := e.open(t, dsn, db.MigrationSet{})
	q, err := jobs.NewQueue(d, jobCfg(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(context.Background()); err != nil {
		t.Fatalf("creating the jobs tables on %s: %v", e.name, err)
	}
	return d, q
}

func runWorker(t *testing.T, q *jobs.Queue, cfg jobs.Config, reg func(*jobs.Worker)) {
	t.Helper()
	runWorkerWith(t, jobs.NewWorker(q, cfg, quiet, jobs.NewMetrics()), reg)
}

func runWorkerWith(t *testing.T, w *jobs.Worker, reg func(*jobs.Worker)) {
	t.Helper()
	reg(w)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		sctx, sc := context.WithTimeout(context.Background(), 5*time.Second)
		defer sc()
		_ = w.Stop(sctx)
		cancel()
		<-done
	})
}

func eventually(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// FOR UPDATE SKIP LOCKED on a real server: several workers, each job exactly once.
func TestJobsRunOnceAcrossCompetingWorkers(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		ctx := context.Background()
		const n = 300
		var mu sync.Mutex
		seen := map[int]int{}
		for range 4 {
			runWorker(t, q, jobCfg(), func(w *jobs.Worker) {
				greet.Handle(w, func(_ context.Context, id int) error {
					mu.Lock()
					seen[id]++
					mu.Unlock()
					return nil
				})
			})
		}
		for i := range n {
			if _, err := greet.Enqueue(ctx, q, i); err != nil {
				t.Fatal(err)
			}
		}
		eventually(t, "all jobs done", 30*time.Second, func() bool {
			st, _ := q.Stats(ctx)
			return st[jobs.StateDone] == n
		})
		mu.Lock()
		defer mu.Unlock()
		for i := range n {
			if seen[i] != 1 {
				t.Fatalf("job %d ran %d times", i, seen[i])
			}
		}
	})
}

func TestJobsRetryDeadAndRetryFromAdmin(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		ctx := context.Background()
		var calls atomic.Int32
		var fixed atomic.Bool
		runWorker(t, q, jobCfg(), func(w *jobs.Worker) {
			greet.Handle(w, func(context.Context, int) error {
				calls.Add(1)
				if fixed.Load() {
					return nil
				}
				return errors.New("broken")
			}, jobs.Backoff(func(int) time.Duration { return 10 * time.Millisecond }))
		})
		id, _ := greet.Enqueue(ctx, q, 1)
		eventually(t, "dead", 10*time.Second, func() bool { i, _ := q.Get(ctx, id); return i.Status == jobs.StateDead })
		if calls.Load() != 3 {
			t.Fatalf("3 attempts expected, got %d", calls.Load())
		}
		fixed.Store(true)
		if err := q.Retry(ctx, id); err != nil {
			t.Fatal(err)
		}
		eventually(t, "done after manual retry", 10*time.Second, func() bool { i, _ := q.Get(ctx, id); return i.Status == jobs.StateDone })
	})
}

func TestJobsEnqueueJoinsTheTransactionAndUniqueKeys(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		d, q := jobsDB(t, e)
		ctx := context.Background()
		_ = d.Tx(ctx, func(ctx context.Context) error {
			if _, err := greet.Enqueue(ctx, q, 1); err != nil {
				t.Error(err)
			}
			return errors.New("business failure")
		})
		if st, _ := q.Stats(ctx); st[jobs.StatePending] != 0 {
			t.Fatalf("a rolled-back transaction must take its jobs with it: %v", st)
		}
		if err := d.Tx(ctx, func(ctx context.Context) error { _, err := greet.Enqueue(ctx, q, 2); return err }); err != nil {
			t.Fatal(err)
		}
		if st, _ := q.Stats(ctx); st[jobs.StatePending] != 1 {
			t.Fatalf("%v", st)
		}
		if _, err := greet.Enqueue(ctx, q, 3, jobs.Unique("k")); err != nil {
			t.Fatal(err)
		}
		if _, err := greet.Enqueue(ctx, q, 4, jobs.Unique("k")); !errors.Is(err, jobs.ErrDuplicate) {
			t.Fatalf("unique key: %v", err)
		}
		// concurrent duplicate enqueues: exactly one wins (partial unique index on a real server)
		var ok atomic.Int32
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := greet.Enqueue(ctx, q, 5, jobs.Unique("race")); err == nil {
					ok.Add(1)
				} else if !errors.Is(err, jobs.ErrDuplicate) {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if ok.Load() != 1 {
			t.Fatalf("exactly one concurrent enqueue may win a unique key, got %d", ok.Load())
		}
	})
}

// A worker that dies mid-job: its lease expires and another worker finishes it.
func TestJobsCrashedWorkersJobIsRecovered(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		ctx := context.Background()
		cfg := jobCfg()
		cfg.VisibilityTimeout = time.Second
		started := make(chan struct{}, 1)
		crashCtx, crash := context.WithCancel(context.Background())
		w1 := jobs.NewWorker(q, cfg, quiet, jobs.NewMetrics())
		greet.Handle(w1, func(ctx context.Context, _ int) error {
			started <- struct{}{}
			<-crashCtx.Done() // never finishes; the process "dies"
			return errors.New("crashed")
		})
		// Simulate a crash by never extending the lease and never reporting: kill
		// the worker's context, and abandon it without a graceful Stop.
		wctx, wcancel := context.WithCancel(context.Background())
		go func() { _ = w1.Run(wctx) }()
		id, _ := greet.Enqueue(ctx, q, 7)
		<-started
		var done atomic.Int32
		runWorker(t, q, cfg, func(w *jobs.Worker) {
			greet.Handle(w, func(context.Context, int) error { done.Add(1); return nil })
		})
		// w1 holds a lease that the second worker cannot take while it is extended;
		// cut w1 off (as a dead process would) and wait for the lease to lapse.
		wcancel()
		crash()
		eventually(t, "job recovered and finished", 20*time.Second, func() bool {
			i, _ := q.Get(ctx, id)
			return i.Status == jobs.StateDone
		})
		if done.Load() != 1 {
			t.Fatalf("the surviving worker must be the one that finished the job: %d", done.Load())
		}
	})
}

// Three schedulers (three app instances) share one schedule: each tick fires once.
func TestJobsSchedulerFiresEachTickOnce(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		for range 3 {
			s := jobs.NewScheduler(q, jobCfg(), quiet)
			if err := jobs.Add(s, "it.tick", jobs.Every(time.Second), greet, 1, jobs.AllowOverlap()); err != nil {
				t.Fatal(err)
			}
			go func() { _ = s.Run(ctx) }()
		}
		time.Sleep(5500 * time.Millisecond)
		cancel()
		st, _ := q.Stats(context.Background())
		total := st[jobs.StatePending] + st[jobs.StateDone] + st[jobs.StateRunning]
		if total < 4 || total > 7 { // ~5 ticks in 5.5s; three instances firing independently would give ~15
			t.Fatalf("expected about 5 fires cluster-wide in 5.5s, got %d (%v)", total, st)
		}
	})
}

var batchStep = jobs.Define[int]("it.batch.step", jobs.DefaultMaxAttempts(1))

// Sequential batches on a real server: four workers compete, yet members run
// strictly one at a time and in order, because each is released in the
// transaction that records its predecessor (serialised by the batch row lock).
func TestJobsSequentialBatchRunsInOrderAcrossWorkers(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		ctx := context.Background()
		const n = 60
		var mu sync.Mutex
		var order []int
		var inflight, peak atomic.Int32
		for range 4 {
			runWorker(t, q, jobCfg(), func(w *jobs.Worker) {
				batchStep.Handle(w, func(_ context.Context, i int) error {
					if c := inflight.Add(1); c > peak.Load() {
						peak.Store(c)
					}
					time.Sleep(2 * time.Millisecond)
					inflight.Add(-1)
					mu.Lock()
					order = append(order, i)
					mu.Unlock()
					return nil
				})
			})
		}
		b := jobs.NewBatch("it-seq", jobs.Sequential())
		for i := range n {
			batchStep.AddTo(b, i)
		}
		id, err := b.Enqueue(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "batch done", 60*time.Second, func() bool {
			bi, err := q.GetBatch(ctx, id)
			return err == nil && bi.Status == jobs.BatchDone
		})
		mu.Lock()
		defer mu.Unlock()
		if len(order) != n || peak.Load() != 1 {
			t.Fatalf("ran %d members with peak concurrency %d, want %d and 1", len(order), peak.Load(), n)
		}
		for i, v := range order {
			if v != i {
				t.Fatalf("members ran out of order: %v", order)
			}
		}
	})
}

// A capped parallel batch with a failure: the halt policy cancels what has not
// started, the counts add up, and the failure callback fires exactly once even
// though several workers finish members at the same moment.
func TestJobsParallelBatchHaltAndCallbackOnce(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, _ string) {
		_, q := jobsDB(t, e)
		ctx := context.Background()
		failed := jobs.Define[string]("it.batch.failed")
		var cb atomic.Int32
		for range 4 {
			runWorker(t, q, jobCfg(), func(w *jobs.Worker) {
				batchStep.Handle(w, func(_ context.Context, i int) error {
					time.Sleep(3 * time.Millisecond)
					if i == 7 {
						return jobs.Permanent(errors.New("boom"))
					}
					return nil
				})
				failed.Handle(w, func(context.Context, string) error { cb.Add(1); return nil })
			})
		}
		b := jobs.NewBatch("it-halt", jobs.MaxParallel(4), jobs.OnFailure(jobs.HaltOnFailure))
		for i := range 100 {
			batchStep.AddTo(b, i)
		}
		failed.OnBatchFailure(b, "x")
		id, err := b.Enqueue(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		var bi jobs.BatchInfo
		eventually(t, "batch failed and settled", 60*time.Second, func() bool {
			bi, err = q.GetBatch(ctx, id)
			return err == nil && bi.Status == jobs.BatchFailed && bi.FinishedAt != nil
		})
		if bi.Dead != 1 || bi.Succeeded+bi.Dead+bi.Canceled != 100 || bi.Canceled == 0 {
			t.Fatalf("counts = %+v", bi)
		}
		eventually(t, "failure callback", 10*time.Second, func() bool { return cb.Load() >= 1 })
		time.Sleep(300 * time.Millisecond)
		if cb.Load() != 1 {
			t.Fatalf("failure callback ran %d times, want 1", cb.Load())
		}
	})
}
