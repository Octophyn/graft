package jobs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
)

type Step struct{ N int }
type Report struct{ Tag string }

var (
	stepJob   = Define[Step]("batch.step", DefaultMaxAttempts(1))
	okJob     = Define[Report]("batch.ok")
	failedJob = Define[Report]("batch.failed")
)

func (r *rig) waitBatch(t *testing.T, id, status string) BatchInfo {
	t.Helper()
	var bi BatchInfo
	waitFor(t, "batch "+status, func() bool {
		var err error
		bi, err = r.q.GetBatch(ctx, id)
		return err == nil && bi.Status == status
	})
	return bi
}

// recorder tracks the order members ran in and how many ran at once.
type recorder struct {
	mu       sync.Mutex
	order    []int
	inflight atomic.Int32
	peak     atomic.Int32
}

func (rc *recorder) handler(hold time.Duration, failOn ...int) func(context.Context, Step) error {
	return func(c context.Context, s Step) error {
		n := rc.inflight.Add(1)
		for {
			p := rc.peak.Load()
			if n <= p || rc.peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(hold)
		rc.inflight.Add(-1)
		rc.mu.Lock()
		rc.order = append(rc.order, s.N)
		rc.mu.Unlock()
		for _, f := range failOn {
			if s.N == f {
				return Permanent(errors.New("boom"))
			}
		}
		return nil
	}
}

func (rc *recorder) ran() []int {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]int(nil), rc.order...)
}

func steps(n int) []Step {
	out := make([]Step, n)
	for i := range out {
		out[i] = Step{N: i + 1}
	}
	return out
}

func TestParallelBatchRunsEverythingAndFiresCallbackOnce(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	rc := &recorder{}
	stepJob.Handle(w, rc.handler(30*time.Millisecond))
	var cbCount atomic.Int32
	var cbBatch atomic.Value
	okJob.Handle(w, func(c context.Context, p Report) error {
		cbCount.Add(1)
		cbBatch.Store(BatchID(c))
		return nil
	})
	start(t, w)

	b := NewBatch("par")
	stepJob.AddEach(b, steps(8))
	okJob.OnBatchComplete(b, Report{Tag: "x"})
	id, err := b.Enqueue(ctx, r.q)
	if err != nil {
		t.Fatal(err)
	}
	bi := r.waitBatch(t, id, BatchDone)
	if bi.Mode != ModeParallel || bi.Total != 8 || bi.Succeeded != 8 || bi.Remaining() != 0 || bi.FinishedAt == nil {
		t.Fatalf("batch info = %+v", bi)
	}
	waitFor(t, "callback", func() bool { return cbCount.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if cbCount.Load() != 1 {
		t.Fatalf("callback ran %d times, want exactly 1", cbCount.Load())
	}
	if cbBatch.Load() != id {
		t.Fatalf("BatchID in callback = %v, want %s", cbBatch.Load(), id)
	}
	if rc.peak.Load() < 2 {
		t.Fatalf("a parallel batch never ran two members at once (peak %d)", rc.peak.Load())
	}
}

func TestSequentialBatchRunsInOrderOneAtATimeAcrossWorkers(t *testing.T) {
	r := newRig(t)
	rc := &recorder{}
	// Three workers (with 4 slots each) compete; the batch must still be serial.
	for range 3 {
		w := r.worker(t, nil)
		stepJob.Handle(w, rc.handler(15*time.Millisecond))
		start(t, w)
	}
	b := NewBatch("seq", Sequential())
	stepJob.AddEach(b, steps(10))
	id, err := b.Enqueue(ctx, r.q)
	if err != nil {
		t.Fatal(err)
	}
	bi := r.waitBatch(t, id, BatchDone)
	if bi.Mode != ModeSequential || bi.OnFailure != HaltOnFailure {
		t.Fatalf("sequential defaults wrong: %+v", bi)
	}
	got := rc.ran()
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("order = %v, want 1..10", got)
		}
	}
	if len(got) != 10 || rc.peak.Load() != 1 {
		t.Fatalf("ran %d members, peak concurrency %d; want 10 and 1", len(got), rc.peak.Load())
	}
}

func TestSequentialHaltOnFailureCancelsTheRestAndFiresFailureCallback(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	rc := &recorder{}
	stepJob.Handle(w, rc.handler(0, 3))
	var okRan, failRan atomic.Int32
	okJob.Handle(w, func(context.Context, Report) error { okRan.Add(1); return nil })
	failedJob.Handle(w, func(context.Context, Report) error { failRan.Add(1); return nil })
	start(t, w)

	b := NewBatch("halt", Sequential())
	stepJob.AddEach(b, steps(6))
	okJob.OnBatchComplete(b, Report{})
	failedJob.OnBatchFailure(b, Report{})
	id, _ := b.Enqueue(ctx, r.q)
	bi := r.waitBatch(t, id, BatchFailed)
	if bi.Succeeded != 2 || bi.Dead != 1 || bi.Canceled != 3 {
		t.Fatalf("counts = %+v, want 2 done, 1 dead, 3 canceled", bi)
	}
	waitFor(t, "failure callback", func() bool { return failRan.Load() == 1 })
	if got := rc.ran(); len(got) != 3 {
		t.Fatalf("members that ran = %v, want only 1..3", got)
	}
	time.Sleep(80 * time.Millisecond)
	if okRan.Load() != 0 || failRan.Load() != 1 {
		t.Fatalf("callbacks ok=%d fail=%d, want 0 and 1", okRan.Load(), failRan.Load())
	}
	jobs, _ := r.q.BatchJobs(ctx, id, 0)
	var states []string
	for _, j := range jobs {
		states = append(states, j.Status)
	}
	want := []string{StateDone, StateDone, StateDead, StateCanceled, StateCanceled, StateCanceled}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("member states = %v, want %v", states, want)
		}
	}
}

func TestSequentialContinueOnFailureSkipsTheDeadMember(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	rc := &recorder{}
	stepJob.Handle(w, rc.handler(0, 2))
	start(t, w)

	b := NewBatch("cont", Sequential(), OnFailure(ContinueOnFailure))
	stepJob.AddEach(b, steps(4))
	id, _ := b.Enqueue(ctx, r.q)
	bi := r.waitBatch(t, id, BatchFailed)
	if bi.Succeeded != 3 || bi.Dead != 1 || bi.Canceled != 0 {
		t.Fatalf("counts = %+v", bi)
	}
	if got := rc.ran(); len(got) != 4 || got[0] != 1 || got[1] != 2 || got[2] != 3 || got[3] != 4 {
		t.Fatalf("order = %v", got)
	}
}

func TestParallelContinueIsTheDefaultAndHaltCancelsPending(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, func(c *Config) { c.Concurrency = 1 }) // one at a time, so "pending" members exist when the first dies
	rc := &recorder{}
	stepJob.Handle(w, rc.handler(0, 1))
	start(t, w)

	// default (continue): everything runs even though member 1 dies
	b := NewBatch("p-cont")
	stepJob.AddEach(b, steps(5))
	id, _ := b.Enqueue(ctx, r.q)
	bi := r.waitBatch(t, id, BatchFailed)
	if bi.OnFailure != ContinueOnFailure || bi.Succeeded != 4 || bi.Dead != 1 {
		t.Fatalf("parallel continue: %+v", bi)
	}

	// halt: pending members are cancelled once one dies
	rc2 := &recorder{}
	r2 := newRig(t)
	w2 := r2.worker(t, func(c *Config) { c.Concurrency = 1 })
	stepJob.Handle(w2, rc2.handler(0, 1))
	start(t, w2)
	b2 := NewBatch("p-halt", OnFailure(HaltOnFailure))
	stepJob.AddEach(b2, steps(5))
	id2, _ := b2.Enqueue(ctx, r2.q)
	bi2 := r2.waitBatch(t, id2, BatchFailed)
	if bi2.Dead != 1 || bi2.Canceled != 4 || bi2.Succeeded != 0 {
		t.Fatalf("parallel halt: %+v", bi2)
	}
}

func TestMaxParallelCapsMembersInFlight(t *testing.T) {
	r := newRig(t)
	rc := &recorder{}
	for range 2 {
		// A lease long enough that it cannot expire under the race detector's
		// slow SQLite writes: this test counts runs, so a reclaim (at-least-once)
		// would be a false failure.
		w := r.worker(t, func(c *Config) { c.VisibilityTimeout = 10 * time.Second })
		stepJob.Handle(w, rc.handler(25*time.Millisecond))
		start(t, w)
	}
	b := NewBatch("cap", MaxParallel(3))
	stepJob.AddEach(b, steps(12))
	id, _ := b.Enqueue(ctx, r.q)
	r.waitBatch(t, id, BatchDone)
	if p := rc.peak.Load(); p > 3 || p < 2 {
		t.Fatalf("peak concurrency = %d, want 2..3", p)
	}
	if len(rc.ran()) != 12 {
		t.Fatalf("ran %d, want 12", len(rc.ran()))
	}
}

func TestBatchEnqueueIsAtomicWithTheCallersTransaction(t *testing.T) {
	r := newRig(t)
	boom := errors.New("rollback")
	var id string
	err := r.d.Tx(ctx, func(c context.Context) error {
		b := NewBatch("tx")
		stepJob.AddEach(b, steps(3))
		var err error
		id, err = b.Enqueue(c, r.q)
		if err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := r.q.GetBatch(ctx, id); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("batch survived a rollback: %v", err)
	}
	if st, _ := r.q.Stats(ctx); st[StatePending]+st[StateWaiting] != 0 {
		t.Fatalf("members survived a rollback: %v", st)
	}
}

func TestBatchKeyDeduplicatesWhileRunningAndFreesOnFinish(t *testing.T) {
	r := newRig(t)
	mk := func() *Batch { return stepJob.AddTo(NewBatch("k", BatchKey("nightly")), Step{N: 1}) }
	if _, err := mk().Enqueue(ctx, r.q); err != nil {
		t.Fatal(err)
	}
	if _, err := mk().Enqueue(ctx, r.q); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("second enqueue = %v, want ErrDuplicate", err)
	}
	// a duplicate inside the caller's transaction must not poison it
	err := r.d.Tx(ctx, func(c context.Context) error {
		if _, err := mk().Enqueue(c, r.q); !errors.Is(err, ErrDuplicate) {
			return errors.New("want duplicate")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("a duplicate batch poisoned the caller's transaction: %v", err)
	}
	w := r.worker(t, nil)
	stepJob.Handle(w, (&recorder{}).handler(0))
	start(t, w)
	waitFor(t, "key freed", func() bool {
		id, err := mk().Enqueue(ctx, r.q)
		return err == nil && id != ""
	})
}

func TestBatchValidation(t *testing.T) {
	r := newRig(t)
	if _, err := NewBatch("e").Enqueue(ctx, r.q); !errors.Is(err, ErrEmptyBatch) {
		t.Fatalf("empty batch: %v", err)
	}
	b := stepJob.AddTo(NewBatch("u"), Step{}, Unique("x"))
	if _, err := b.Enqueue(ctx, r.q); err == nil {
		t.Fatal("Unique on a batch member should be rejected")
	}
	if _, err := stepJob.AddTo(NewBatch("p", OnFailure("nope")), Step{}).Enqueue(ctx, r.q); err == nil {
		t.Fatal("unknown failure policy should be rejected")
	}
}

func TestCancelBatchLetsRunningFinishAndCancelsTheRest(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	release := make(chan struct{})
	started := make(chan int, 10)
	var failRan atomic.Int32
	stepJob.Handle(w, func(c context.Context, s Step) error {
		started <- s.N
		<-release
		return nil
	})
	failedJob.Handle(w, func(context.Context, Report) error { failRan.Add(1); return nil })
	start(t, w)

	b := NewBatch("cancel", Sequential())
	stepJob.AddEach(b, steps(4))
	failedJob.OnBatchFailure(b, Report{})
	id, _ := b.Enqueue(ctx, r.q)
	if n := <-started; n != 1 {
		t.Fatalf("first member = %d", n)
	}
	if err := r.q.CancelBatch(ctx, id); err != nil {
		t.Fatal(err)
	}
	if bi, _ := r.q.GetBatch(ctx, id); bi.Status != BatchCanceled || bi.Canceled != 3 || bi.FinishedAt != nil {
		t.Fatalf("right after cancel (member 1 still running): %+v", bi)
	}
	close(release)
	bi := r.waitBatch(t, id, BatchCanceled)
	waitFor(t, "finished", func() bool { bi, _ = r.q.GetBatch(ctx, id); return bi.FinishedAt != nil })
	if bi.Succeeded != 1 || bi.Canceled != 3 {
		t.Fatalf("after drain: %+v", bi)
	}
	waitFor(t, "failure callback", func() bool { return failRan.Load() == 1 })
	select {
	case n := <-started:
		t.Fatalf("member %d started after cancel", n)
	case <-time.After(100 * time.Millisecond):
	}
	if err := r.q.CancelBatch(ctx, id); err != nil {
		t.Fatalf("cancelling a finished batch should be a no-op: %v", err)
	}
	if err := r.q.CancelBatch(ctx, "nope"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("unknown batch: %v", err)
	}
}

func TestMembersCannotBeRetriedOrDeletedIndividually(t *testing.T) {
	r := newRig(t)
	b := stepJob.AddEach(NewBatch("m", Sequential()), steps(2))
	id, _ := b.Enqueue(ctx, r.q)
	jobs, _ := r.q.BatchJobs(ctx, id, 0)
	if len(jobs) != 2 || jobs[0].Status != StatePending || jobs[1].Status != StateWaiting || jobs[0].BatchID == nil {
		t.Fatalf("members = %+v", jobs)
	}
	if err := r.q.Delete(ctx, jobs[0].ID); !errors.Is(err, ErrBatchMember) {
		t.Fatalf("Delete = %v", err)
	}
	if err := r.q.Retry(ctx, jobs[0].ID); !errors.Is(err, ErrBatchMember) {
		t.Fatalf("Retry = %v", err)
	}
	if err := r.q.DeleteBatch(ctx, id); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.q.Stats(ctx); st[StatePending]+st[StateWaiting] != 0 {
		t.Fatalf("DeleteBatch left members: %v", st)
	}
	if err := r.q.DeleteBatch(ctx, id); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("second DeleteBatch = %v", err)
	}
}

func TestRetryBatchResumesTheFailedAndCancelledMembers(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	rc := &recorder{}
	var broken atomic.Bool
	broken.Store(true)
	stepJob.Handle(w, func(c context.Context, s Step) error {
		if s.N == 2 && broken.Load() {
			return Permanent(errors.New("still broken"))
		}
		return rc.handler(0)(c, s)
	})
	var okRan atomic.Int32
	okJob.Handle(w, func(context.Context, Report) error { okRan.Add(1); return nil })
	start(t, w)

	b := NewBatch("retry", Sequential())
	stepJob.AddEach(b, steps(4))
	okJob.OnBatchComplete(b, Report{})
	id, _ := b.Enqueue(ctx, r.q)
	r.waitBatch(t, id, BatchFailed)
	waitFor(t, "finished", func() bool { bi, _ := r.q.GetBatch(ctx, id); return bi.FinishedAt != nil })

	if err := r.q.RetryBatch(ctx, "nope"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("unknown batch: %v", err)
	}
	broken.Store(false)
	if err := r.q.RetryBatch(ctx, id); err != nil {
		t.Fatal(err)
	}
	bi := r.waitBatch(t, id, BatchDone)
	if bi.Total != 4 || bi.Succeeded != 4 || bi.Dead != 0 || bi.Canceled != 0 {
		t.Fatalf("after retry: %+v", bi)
	}
	// 1 ran in the first pass; 2 failed before being recorded, so after the retry
	// the chain resumes 2, 3, 4 in order and 1 is not run again.
	if got := rc.ran(); len(got) != 4 || got[0] != 1 || got[1] != 2 || got[2] != 3 || got[3] != 4 {
		t.Fatalf("members run = %v, want [1 2 3 4]", got)
	}
	waitFor(t, "completion callback", func() bool { return okRan.Load() == 1 })
	if err := r.q.RetryBatch(ctx, id); !errors.Is(err, ErrNothingToRetry) {
		t.Fatalf("retrying a done batch = %v", err)
	}
}

func TestBatchesListAndFilter(t *testing.T) {
	r := newRig(t)
	for _, n := range []string{"a", "b"} {
		if _, err := stepJob.AddTo(NewBatch(n), Step{}).Enqueue(ctx, r.q); err != nil {
			t.Fatal(err)
		}
	}
	all, err := r.q.Batches(ctx, "", 0)
	if err != nil || len(all) != 2 {
		t.Fatalf("Batches = %v, %v", all, err)
	}
	if run, _ := r.q.Batches(ctx, BatchRunning, 10); len(run) != 2 {
		t.Fatalf("running = %d", len(run))
	}
	if done, _ := r.q.Batches(ctx, BatchDone, 10); len(done) != 0 {
		t.Fatalf("done = %d", len(done))
	}
}

func TestLargeBatchInsertsInChunks(t *testing.T) {
	r := newRig(t)
	b := NewBatch("big")
	stepJob.AddEach(b, steps(237))
	id, err := b.Enqueue(ctx, r.q)
	if err != nil {
		t.Fatal(err)
	}
	if bi, _ := r.q.GetBatch(ctx, id); bi.Total != 237 {
		t.Fatalf("total = %d", bi.Total)
	}
	if st, _ := r.q.Stats(ctx); st[StatePending] != 237 {
		t.Fatalf("pending = %d", st[StatePending])
	}
}

func TestStartUpgradesAJobsTableFromBeforeBatches(t *testing.T) {
	d := newDB(t)
	old := `CREATE TABLE graft_jobs (id VARCHAR(32) PRIMARY KEY, queue VARCHAR(64) NOT NULL, name VARCHAR(128) NOT NULL, payload TEXT NOT NULL, status VARCHAR(16) NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL, run_at TIMESTAMP NOT NULL, locked_by VARCHAR(64), locked_until TIMESTAMP, last_error TEXT,
		unique_key VARCHAR(255) UNIQUE, request_id VARCHAR(64), tenant VARCHAR(64), meta TEXT, created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL)`
	if _, err := d.Exec(ctx, old); err != nil {
		t.Fatal(err)
	}
	q, err := NewQueue(d, testCfg(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil { // idempotent
		t.Fatal(err)
	}
	if _, err := stepJob.AddTo(NewBatch("after-upgrade"), Step{}).Enqueue(ctx, q); err != nil {
		t.Fatal(err)
	}
}

func TestMetricsCountFinishedBatches(t *testing.T) {
	r := newRig(t)
	m := NewMetrics()
	r.q.m = m
	w := r.worker(t, nil)
	w.q.m = m
	stepJob.Handle(w, (&recorder{}).handler(0))
	start(t, w)
	id, _ := stepJob.AddTo(NewBatch("m"), Step{}).Enqueue(ctx, r.q)
	r.waitBatch(t, id, BatchDone)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.batches[BatchDone] != 1 {
		t.Fatalf("batches finished = %v", m.batches)
	}
}
