package jobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/tracetest"

	_ "modernc.org/sqlite"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type Welcome struct {
	UserID int    `json:"user_id"`
	Email  string `json:"email"`
}

var SendWelcome = Define[Welcome]("email.welcome", DefaultMaxAttempts(3))

func testCfg() Config {
	return Config{Concurrency: 4, Queues: []string{"default"}, PollInterval: 10 * time.Millisecond, VisibilityTimeout: 300 * time.Millisecond,
		MaxAttempts: 5, AutoMigrate: true, DoneRetention: time.Hour, DeadRetention: time.Hour, Scheduler: true}
}

// newDB opens a file-backed SQLite database (WAL + busy timeout) so that
// several workers can really compete for rows, as they would on Postgres.
func newDB(t *testing.T) *db.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.db")
	d, err := db.New(db.Config{Driver: "sqlite",
		DSN:          "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		MaxOpenConns: 8, MaxIdleConns: 8, PingTimeout: time.Second, Migrate: "off", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour},
		quiet, "test", db.MigrationSet{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d
}

type rig struct {
	d *db.DB
	q *Queue
}

func newRig(t *testing.T) *rig {
	t.Helper()
	d := newDB(t)
	q, err := NewQueue(d, testCfg(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &rig{d, q}
}

// worker returns a started worker; it is stopped (drained) at test end.
func (r *rig) worker(t *testing.T, mod func(*Config)) *Worker {
	t.Helper()
	cfg := testCfg()
	if mod != nil {
		mod(&cfg)
	}
	q := *r.q
	q.cfg = cfg
	w := NewWorker(&q, cfg, quiet, NewMetrics())
	return w
}

func start(t *testing.T, w *Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		sctx, scancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer scancel()
		_ = w.Stop(sctx)
		cancel()
		<-done
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (r *rig) info(t *testing.T, id string) Info {
	t.Helper()
	i, err := r.q.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

func (r *rig) state(t *testing.T, id string) string { return r.info(t, id).Status }

var ctx = context.Background()

// ---- processing

func TestEnqueueRunsHandlerWithTypedPayloadAndContext(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	got := make(chan Welcome, 1)
	var reqID, tenant atomic.Value
	SendWelcome.Handle(w, func(c context.Context, m Welcome) error {
		reqID.Store(graft.RequestID(c))
		tenant.Store(graft.TenantFrom(c))
		got <- m
		return nil
	})
	start(t, w)

	// the request id and tenant of the enqueuer travel with the job
	ectx := graft.WithTenant(graft.WithRequestID(ctx, "req-123"), "acme")
	id, err := SendWelcome.Enqueue(ectx, r.q, Welcome{UserID: 42, Email: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m != (Welcome{42, "ada@example.com"}) {
			t.Fatalf("%+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("job did not run")
	}
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	if reqID.Load() != "req-123" || tenant.Load() != "acme" {
		t.Fatalf("context must cross the async boundary: %v %v", reqID.Load(), tenant.Load())
	}
	if r.info(t, id).Attempts != 1 {
		t.Fatal("one attempt")
	}
}

func TestRetryThenSucceed(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	var calls atomic.Int32
	SendWelcome.Handle(w, func(context.Context, Welcome) error {
		if calls.Add(1) < 3 {
			return errors.New("smtp timeout")
		}
		return nil
	}, Backoff(func(int) time.Duration { return 5 * time.Millisecond }))
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	waitFor(t, "done after retries", func() bool { return r.state(t, id) == StateDone })
	if i := r.info(t, id); i.Attempts != 3 || calls.Load() != 3 {
		t.Fatalf("%+v calls=%d", i, calls.Load())
	}
}

func TestDeadAfterMaxAttemptsAndRetryFromAdmin(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	var calls atomic.Int32
	var succeed atomic.Bool
	SendWelcome.Handle(w, func(context.Context, Welcome) error {
		calls.Add(1)
		if succeed.Load() {
			return nil
		}
		return errors.New("always broken")
	}, Backoff(func(int) time.Duration { return time.Millisecond }))
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{}) // job default: 3 attempts
	waitFor(t, "dead", func() bool { return r.state(t, id) == StateDead })
	i := r.info(t, id)
	if calls.Load() != 3 || i.Attempts != 3 || i.LastError == nil || !strings.Contains(*i.LastError, "always broken") {
		t.Fatalf("%+v calls=%d", i, calls.Load())
	}
	dead, _ := r.q.Dead(ctx, 10)
	if len(dead) != 1 || dead[0].ID != id {
		t.Fatalf("%+v", dead)
	}
	// fix the bug, retry the dead job
	succeed.Store(true)
	if err := r.q.Retry(ctx, id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "done after manual retry", func() bool { return r.state(t, id) == StateDone })
	if err := r.q.Retry(ctx, id); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("only dead jobs can be retried: %v", err)
	}
}

func TestPermanentErrorSkipsRetriesAndPanicIsAFailure(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	var perm, pan atomic.Int32
	Define[int]("perm").Handle(w, func(context.Context, int) error { perm.Add(1); return Permanent(errors.New("invalid input")) })
	Define[int]("panic").Handle(w, func(context.Context, int) error { pan.Add(1); panic("handler bug") },
		Backoff(func(int) time.Duration { return time.Millisecond }))
	start(t, w)
	pid, _ := Define[int]("perm").Enqueue(ctx, r.q, 1)
	xid, _ := Define[int]("panic").Enqueue(ctx, r.q, 1, MaxAttempts(2))
	waitFor(t, "both dead", func() bool { return r.state(t, pid) == StateDead && r.state(t, xid) == StateDead })
	if perm.Load() != 1 {
		t.Fatalf("a Permanent error must not be retried, ran %d times", perm.Load())
	}
	if pan.Load() != 2 {
		t.Fatalf("a panic is an ordinary failure: retried until attempts run out, got %d", pan.Load())
	}
	if e := r.info(t, xid).LastError; e == nil || !strings.Contains(*e, "panicked") {
		t.Fatalf("%v", e)
	}
}

func TestBadPayloadIsPermanent(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	SendWelcome.Handle(w, func(context.Context, Welcome) error {
		t.Error("handler must not run for an undecodable payload")
		return nil
	})
	start(t, w)
	_, err := r.d.Exec(ctx, "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, created_at, updated_at) VALUES ('bad','default','email.welcome','{nope','pending',0,5,?,?,?)",
		time.Now().UTC(), time.Now().UTC(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "dead", func() bool { return r.state(t, "bad") == StateDead })
	if r.info(t, "bad").Attempts != 1 {
		t.Fatal("retrying cannot fix a corrupt payload")
	}
}

func TestDelayRunAtAndQueues(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, func(c *Config) { c.Queues = []string{"default", "mail"} })
	ran := make(chan string, 4)
	SendWelcome.Handle(w, func(_ context.Context, m Welcome) error { ran <- m.Email; return nil })
	start(t, w)
	start := time.Now()
	_, _ = SendWelcome.Enqueue(ctx, r.q, Welcome{Email: "delayed"}, Delay(200*time.Millisecond))
	_, _ = SendWelcome.Enqueue(ctx, r.q, Welcome{Email: "other-queue"}, OnQueue("mail"))
	_, _ = SendWelcome.Enqueue(ctx, r.q, Welcome{Email: "unserved"}, OnQueue("nobody-listens"))
	got := map[string]time.Duration{}
	for range 2 {
		select {
		case e := <-ran:
			got[e] = time.Since(start)
		case <-time.After(3 * time.Second):
			t.Fatalf("only got %v", got)
		}
	}
	if got["delayed"] < 190*time.Millisecond {
		t.Fatalf("a delayed job must not run early: %v", got["delayed"])
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case e := <-ran:
		t.Fatalf("a queue nobody serves must stay untouched, but %q ran", e)
	default:
	}
}

func TestWorkerIgnoresJobsItHasNoHandlerFor(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	SendWelcome.Handle(w, func(context.Context, Welcome) error { return nil })
	start(t, w)
	other, _ := Define[int]("someone.elses").Enqueue(ctx, r.q, 1)
	time.Sleep(100 * time.Millisecond)
	if i := r.info(t, other); i.Status != StatePending || i.Attempts != 0 {
		t.Fatalf("a job for another service must stay pending for it: %+v", i)
	}
}

func TestUniqueJobs(t *testing.T) {
	r := newRig(t)
	job := Define[int]("report")
	id1, err := job.Enqueue(ctx, r.q, 1, Unique("daily-report"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := job.Enqueue(ctx, r.q, 2, Unique("daily-report")); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("a second enqueue while queued is a duplicate: %v", err)
	}
	if _, err := job.Enqueue(ctx, r.q, 3); err != nil {
		t.Fatalf("jobs without a unique key never collide: %v", err)
	}
	w := r.worker(t, nil)
	job.Handle(w, func(context.Context, int) error { return nil })
	start(t, w)
	waitFor(t, "done", func() bool { return r.state(t, id1) == StateDone })
	if _, err := job.Enqueue(ctx, r.q, 4, Unique("daily-report")); err != nil {
		t.Fatalf("the key is free once the job has finished: %v", err)
	}
}

func TestEnqueueJoinsTheTransaction(t *testing.T) {
	r := newRig(t)
	_ = r.d.Tx(ctx, func(ctx context.Context) error {
		_, err := SendWelcome.Enqueue(ctx, r.q, Welcome{Email: "rolled-back"})
		if err != nil {
			t.Error(err)
		}
		return errors.New("business logic failed")
	})
	st, _ := r.q.Stats(ctx)
	if st[StatePending] != 0 {
		t.Fatalf("a rolled-back transaction must take its jobs with it: %v", st)
	}
	err := r.d.Tx(ctx, func(ctx context.Context) error {
		_, err := SendWelcome.Enqueue(ctx, r.q, Welcome{Email: "committed"})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ = r.q.Stats(ctx); st[StatePending] != 1 {
		t.Fatalf("%v", st)
	}
}

// ---- reliability

func TestCrashedWorkersJobIsRecovered(t *testing.T) {
	r := newRig(t)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	// Simulate a worker that claimed the job and died: running, lease in the past.
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET status='running', attempts=1, locked_by='dead-worker', locked_until=? WHERE id=?", past, id); err != nil {
		t.Fatal(err)
	}
	w := r.worker(t, nil)
	ran := make(chan struct{}, 1)
	SendWelcome.Handle(w, func(context.Context, Welcome) error { ran <- struct{}{}; return nil })
	start(t, w)
	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("a job abandoned by a dead worker must be picked up after its lease expires")
	}
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	if r.info(t, id).Attempts != 2 {
		t.Fatal("the crashed attempt counts, so a poison job cannot crash workers forever")
	}
}

func TestLeaseIsExtendedForLongJobs(t *testing.T) {
	r := newRig(t)
	runs := atomic.Int32{}
	handler := func(context.Context, Welcome) error { runs.Add(1); time.Sleep(900 * time.Millisecond); return nil } // 3x the lease
	w1, w2 := r.worker(t, nil), r.worker(t, nil)
	SendWelcome.Handle(w1, handler)
	SendWelcome.Handle(w2, handler)
	start(t, w1)
	start(t, w2)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	if runs.Load() != 1 {
		t.Fatalf("heartbeats must keep the lease so a slow job is not run twice, ran %d times", runs.Load())
	}
}

func TestLostLeaseCancelsTheJobAndDiscardsItsResult(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	started := make(chan struct{})
	cancelled := make(chan struct{})
	SendWelcome.Handle(w, func(c context.Context, _ Welcome) error {
		close(started)
		select {
		case <-c.Done():
			close(cancelled)
			return c.Err()
		case <-time.After(5 * time.Second):
			return nil
		}
	})
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	<-started
	// Another worker steals the lease (e.g. after a long GC pause or partition).
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET locked_by='thief' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("a worker that lost its lease must stop the job")
	}
	time.Sleep(100 * time.Millisecond)
	if i := r.info(t, id); i.Status != StateRunning {
		t.Fatalf("the evicted worker must not overwrite the new owner's state: %+v", i)
	}
}

func TestEachJobRunsOnceAcrossCompetingWorkers(t *testing.T) {
	r := newRig(t)
	const n = 60
	var mu sync.Mutex
	seen := map[int]int{}
	handler := func(_ context.Context, m Welcome) error {
		mu.Lock()
		seen[m.UserID]++
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		return nil
	}
	for range 3 {
		// A long lease isolates what this test checks: that claims are exclusive.
		// (With a lease shorter than a stalled database write, redelivery is
		// legitimate at-least-once behaviour, covered by the lease tests.)
		w := r.worker(t, func(c *Config) { c.VisibilityTimeout = 10 * time.Second })
		SendWelcome.Handle(w, handler)
		start(t, w)
	}
	for i := range n {
		if _, err := SendWelcome.Enqueue(ctx, r.q, Welcome{UserID: i}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "all done", func() bool {
		st, _ := r.q.Stats(ctx)
		return st[StateDone] == n
	})
	mu.Lock()
	defer mu.Unlock()
	for i := range n {
		if seen[i] != 1 {
			t.Fatalf("job %d ran %d times: workers must never claim the same job", i, seen[i])
		}
	}
}

func TestConcurrencyLimit(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, func(c *Config) { c.Concurrency = 3 })
	var cur, peak atomic.Int32
	SendWelcome.Handle(w, func(context.Context, Welcome) error {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		cur.Add(-1)
		return nil
	})
	start(t, w)
	for i := range 12 {
		_, _ = SendWelcome.Enqueue(ctx, r.q, Welcome{UserID: i})
	}
	waitFor(t, "done", func() bool { st, _ := r.q.Stats(ctx); return st[StateDone] == 12 })
	if p := peak.Load(); p != 3 {
		t.Fatalf("expected the worker to run exactly 3 at a time at peak, got %d", p)
	}
}

func TestJobTimeout(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	SendWelcome.Handle(w, func(c context.Context, _ Welcome) error { <-c.Done(); return c.Err() },
		Timeout(30*time.Millisecond), Backoff(func(int) time.Duration { return time.Millisecond }))
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{}, MaxAttempts(1))
	waitFor(t, "dead", func() bool { return r.state(t, id) == StateDead })
	if e := r.info(t, id).LastError; e == nil || !strings.Contains(*e, "deadline") {
		t.Fatalf("%v", e)
	}
}

// ---- shutdown

func TestGracefulDrainWaitsForRunningJobs(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	started := make(chan struct{})
	SendWelcome.Handle(w, func(context.Context, Welcome) error { close(started); time.Sleep(200 * time.Millisecond); return nil })
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = w.Run(runCtx); close(done) }()
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	<-started
	sctx, scancel := context.WithTimeout(ctx, 3*time.Second)
	defer scancel()
	_ = w.Stop(sctx) // returns only after the job finished
	cancel()
	<-done
	if r.state(t, id) != StateDone {
		t.Fatalf("a job in flight at shutdown must be allowed to finish: %s", r.state(t, id))
	}
}

func TestForcedDrainReleasesJobWithoutSpendingAnAttempt(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	started := make(chan struct{})
	SendWelcome.Handle(w, func(c context.Context, _ Welcome) error { close(started); <-c.Done(); return c.Err() })
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = w.Run(runCtx); close(done) }()
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	<-started
	sctx, scancel := context.WithTimeout(ctx, 100*time.Millisecond) // a deadline the job will not meet
	defer scancel()
	_ = w.Stop(sctx)
	cancel()
	<-done
	i := r.info(t, id)
	if i.Status != StatePending || i.Attempts != 0 {
		t.Fatalf("an interrupted job goes back to the queue and the attempt is refunded: %+v", i)
	}
}

func TestConcurrencyZeroDisablesProcessing(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, func(c *Config) { c.Concurrency = 0 })
	SendWelcome.Handle(w, func(context.Context, Welcome) error { t.Error("must not run"); return nil })
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	time.Sleep(80 * time.Millisecond)
	if r.state(t, id) != StatePending {
		t.Fatal("an API-only instance can enqueue but never processes")
	}
}

func TestCleanDeletesOldFinishedJobs(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, func(c *Config) { c.DoneRetention = time.Hour; c.DeadRetention = time.Hour })
	old := time.Now().UTC().Add(-2 * time.Hour)
	for _, st := range []string{StateDone, StateDead} {
		_, _ = r.d.Exec(ctx, "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, created_at, updated_at) VALUES (?, 'default','x','{}',?,1,1,?,?,?)",
			"old-"+st, st, old, old, old)
		_, _ = r.d.Exec(ctx, "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, created_at, updated_at) VALUES (?, 'default','x','{}',?,1,1,?,?,?)",
			"new-"+st, st, time.Now().UTC(), time.Now().UTC(), time.Now().UTC())
	}
	w.clean(ctx)
	for _, id := range []string{"old-done", "old-dead"} {
		if _, err := r.q.Get(ctx, id); !errors.Is(err, db.ErrNotFound) {
			t.Errorf("%s should have been cleaned", id)
		}
	}
	for _, id := range []string{"new-done", "new-dead"} {
		if _, err := r.q.Get(ctx, id); err != nil {
			t.Errorf("%s must be kept: %v", id, err)
		}
	}
}

func TestMetrics(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	var fail atomic.Bool
	fail.Store(true)
	SendWelcome.Handle(w, func(context.Context, Welcome) error {
		if fail.CompareAndSwap(true, false) {
			return errors.New("once")
		}
		return nil
	}, Backoff(func(int) time.Duration { return time.Millisecond }))
	w.m.q = r.q
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	got := map[string]float64{}
	for _, s := range w.m.Metrics() {
		key := s.Name
		if s.Labels["outcome"] != "" {
			key += "/" + s.Labels["outcome"]
		}
		if s.Labels["state"] != "" {
			key += "/" + s.Labels["state"]
		}
		got[key] = s.Value
	}
	if got["jobs_processed_total/succeeded"] != 1 || got["jobs_processed_total/retried"] != 1 || got["jobs_run_seconds_count"] != 2 {
		t.Fatalf("%v", got)
	}
	if _, ok := got["jobs_queue_depth/pending"]; !ok {
		t.Fatalf("queue depth gauge missing: %v", got)
	}
}

func TestUnsupportedDialectIsRejected(t *testing.T) {
	if c, err := lockClause("postgres"); err != nil || !strings.Contains(c, "SKIP LOCKED") {
		t.Fatalf("Postgres workers must skip locked rows: %q %v", c, err)
	}
	if c, err := lockClause("sqlite"); err != nil || c != "" {
		t.Fatalf("%q %v", c, err)
	}
	if c, err := lockClause("mysql"); err != nil || !strings.Contains(c, "SKIP LOCKED") {
		t.Fatalf("MySQL workers must skip locked rows: %q %v", c, err)
	}
	if _, err := lockClause("clickhouse"); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("a dialect without row locks is refused: %v", err)
	}
}

func TestMySQLTableDefinitions(t *testing.T) {
	ddl := mysqlDDL(jobsDDL)
	if strings.Contains(ddl, " TIMESTAMP") || !strings.Contains(ddl, "run_at       DATETIME(6)") || !strings.Contains(ddl, "payload      LONGTEXT") {
		t.Fatalf("MySQL needs microsecond DATETIMEs and LONGTEXT payloads:\n%s", ddl)
	}
	if !duplicateUnique(errors.New("Error 1062 (23000): Duplicate entry 'x' for key 'graft_jobs.unique_key'")) ||
		duplicateUnique(errors.New("Error 1062 (23000): Duplicate entry 'x' for key 'graft_jobs.PRIMARY'")) ||
		duplicateUnique(nil) {
		t.Fatal("only a duplicate unique_key is a duplicate job")
	}
}

// ---- tracing

func TestJobsContinueTheTraceOfTheRequestThatEnqueuedThem(t *testing.T) {
	rec := tracetest.Install(t)
	r := newRig(t)
	w := r.worker(t, nil)
	var calls atomic.Int32
	var handlerTrace atomic.Value
	SendWelcome.Handle(w, func(c context.Context, _ Welcome) error {
		handlerTrace.Store(graft.TraceID(c))
		if calls.Add(1) == 1 {
			return errors.New("first attempt fails")
		}
		return nil
	}, Backoff(func(int) time.Duration { return time.Millisecond }))
	start(t, w)

	rctx, request := graft.StartSpan(ctx, graft.SpanServer, "POST /signup")
	id, err := SendWelcome.Enqueue(rctx, r.q, Welcome{UserID: 1})
	request.End(nil)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })

	req, _ := rec.Find("POST /signup")
	enq, ok := rec.Find("enqueue email.welcome")
	if !ok || enq.TraceID != req.TraceID || enq.ParentID != req.SpanID || enq.Kind != graft.SpanProducer {
		t.Fatalf("enqueueing is a producer span under the request: %+v", enq)
	}
	attempts := rec.Named("job email.welcome")
	if len(attempts) != 2 {
		t.Fatalf("each attempt is its own span: %+v", attempts)
	}
	for _, a := range attempts {
		if a.TraceID != req.TraceID || a.ParentID != enq.SpanID || a.Kind != graft.SpanConsumer {
			t.Fatalf("the job runs in the trace of the request that enqueued it, parented to the enqueue span: %+v", a)
		}
	}
	if attempts[0].Err == nil || attempts[1].Err != nil || attempts[1].Attrs["job.attempt"] != 2 {
		t.Fatalf("a failed attempt marks its span, the retry succeeds: %+v", attempts)
	}
	if handlerTrace.Load() != req.TraceID {
		t.Fatalf("the handler's context carries the trace id for logs: %v", handlerTrace.Load())
	}
}

func TestOlderJobsTablesGainTheTraceColumn(t *testing.T) {
	d := newDB(t)
	// the table as an earlier version created it: no "meta" column
	old := strings.Replace(jobsDDL, "	meta         TEXT,\n", "", 1)
	if old == jobsDDL {
		t.Fatal("test setup: the DDL no longer has a meta column to remove")
	}
	if _, err := d.Exec(ctx, old); err != nil {
		t.Fatal(err)
	}
	q, err := NewQueue(d, testCfg(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatalf("upgrading must not fail: %v", err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatalf("and must be repeatable: %v", err)
	}
	if _, err := SendWelcome.Enqueue(ctx, q, Welcome{}); err != nil {
		t.Fatalf("the upgraded table accepts jobs: %v", err)
	}
}

// A job whose worker died during every attempt is not run again once its
// attempts are used up: it would take down the next worker too.
func TestAJobThatKeepsKillingItsWorkerGoesDead(t *testing.T) {
	r := newRig(t)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	max := r.info(t, id).MaxAttempts
	past := time.Now().UTC().Add(-time.Minute)
	// Its last attempt, and the grace runs after it, were each claimed by a worker that died mid-run.
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET status='running', attempts=?, locked_by='dead-worker', locked_until=? WHERE id=?", max+crashGrace, past, id); err != nil {
		t.Fatal(err)
	}
	w := r.worker(t, nil)
	var ran atomic.Bool
	SendWelcome.Handle(w, func(context.Context, Welcome) error { ran.Store(true); return nil })
	start(t, w)
	waitFor(t, "dead", func() bool { return r.state(t, id) == StateDead })
	if ran.Load() {
		t.Fatal("a job past its attempts must not run again")
	}
	if e := r.info(t, id).LastError; e == nil || !strings.Contains(*e, "stopped without finishing") {
		t.Fatalf("the reason is recorded: %v", e)
	}
}

// A job whose last attempt lost its lease (its worker could not renew it in a
// database stall, say) may well have run: it runs again rather than going dead.
func TestALostLeaseOnTheLastAttemptRunsAgain(t *testing.T) {
	r := newRig(t)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	max := r.info(t, id).MaxAttempts
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET status='running', attempts=?, locked_by='stalled-worker', locked_until=? WHERE id=?", max, past, id); err != nil {
		t.Fatal(err)
	}
	w := r.worker(t, nil)
	var ran atomic.Bool
	SendWelcome.Handle(w, func(context.Context, Welcome) error { ran.Store(true); return nil })
	start(t, w)
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	if !ran.Load() {
		t.Fatal("the job must run again")
	}
}

// A lease can lapse while its own worker is still running the job (a stall
// before the first renewal). The worker's next poll must not reclaim the job
// it is running: that would run it twice in one process, and the renewal
// cannot tell the two runs apart (both hold the same worker id).
func TestAWorkerDoesNotReclaimAJobItIsRunning(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, func(c *Config) { c.VisibilityTimeout = 30 * time.Second }) // no renewal during the test
	var runs atomic.Int32
	release := make(chan struct{})
	SendWelcome.Handle(w, func(context.Context, Welcome) error { runs.Add(1); <-release; return nil })
	start(t, w)
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	waitFor(t, "running", func() bool { return runs.Load() == 1 })
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET locked_until=? WHERE id=?", past, id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // 30 poll intervals
	close(release)
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	if n := runs.Load(); n != 1 {
		t.Fatalf("the worker reclaimed the job it was running: ran %d times", n)
	}
}

// A job left running under this worker's id but no longer running here (its
// outcome could not be recorded) is still reclaimed by the same worker once
// the lease lapses: a single-instance deployment must not strand it.
func TestAWorkerReclaimsItsOwnAbandonedJob(t *testing.T) {
	r := newRig(t)
	w := r.worker(t, nil)
	var ran atomic.Bool
	SendWelcome.Handle(w, func(context.Context, Welcome) error { ran.Store(true); return nil })
	id, _ := SendWelcome.Enqueue(ctx, r.q, Welcome{})
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET status='running', attempts=1, locked_by=?, locked_until=? WHERE id=?", w.id, past, id); err != nil {
		t.Fatal(err)
	}
	start(t, w)
	waitFor(t, "done", func() bool { return r.state(t, id) == StateDone })
	if !ran.Load() {
		t.Fatal("the job must run")
	}
}
