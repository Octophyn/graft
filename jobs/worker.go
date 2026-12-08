package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"os"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// Worker claims jobs and runs their handlers. It is a graft Runner (the poll
// loop) and Stopper (graceful drain): on shutdown it stops claiming, lets
// running jobs finish within the shutdown deadline, and hands any still
// running back to the queue without spending an attempt.
//
// Reliability model: a claim is a lease (visibility_timeout). It is extended
// while the job runs, so long jobs are safe; if the process dies the lease
// lapses and another worker picks the job up. A worker that has lost its lease
// cancels the job's context and its results are discarded, so two workers
// never both complete the same attempt.
type Worker struct {
	q      *Queue
	cfg    Config
	log    *slog.Logger
	id     string
	m      *Metrics
	jobCtx context.Context // parent of every job's context; cancelled on forced drain
	cancel context.CancelFunc

	mu       sync.RWMutex
	handlers map[string]*handler

	running sync.WaitGroup
	slots   chan struct{}

	activeMu sync.Mutex
	active   map[string]struct{} // ids of the jobs this worker is executing now
	draining atomic.Bool
	wake     chan struct{}
}

// NewWorker builds the worker.
func NewWorker(q *Queue, cfg Config, log *slog.Logger, m *Metrics) *Worker {
	host, _ := os.Hostname()
	ctx, cancel := context.WithCancel(context.Background())
	return &Worker{q: q, cfg: cfg, log: log.With("component", "jobs"), m: m,
		id: fmt.Sprintf("%.40s-%d-%s", host, os.Getpid(), newID()[:6]), jobCtx: ctx, cancel: cancel,
		handlers: map[string]*handler{}, active: map[string]struct{}{}, slots: make(chan struct{}, max(cfg.Concurrency, 1)), wake: make(chan struct{}, 1)}
}

func (w *Worker) register(h *handler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, dup := w.handlers[h.name]; dup {
		panic(fmt.Sprintf("jobs: job %q already has a handler", h.name))
	}
	w.handlers[h.name] = h
}

func (w *Worker) handlerNames() []string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	names := make([]string, 0, len(w.handlers))
	for n := range w.handlers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (w *Worker) handlerFor(name string) *handler {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.handlers[name]
}

// claimed is a job this worker holds the lease on.
type claimed struct {
	ID          string
	Name        string
	Payload     string
	Attempts    int
	MaxAttempts int
	RequestID   *string
	Tenant      *string
	Meta        *string // propagated trace context (JSON), written at enqueue
	BatchID     *string // set for batch members and batch callbacks
	BatchPos    *int    // >= 0 for a member; -1 for a callback
}

// member reports whether the job is a batch member (whose outcome the batch
// must account for), as opposed to an ordinary job or a batch callback.
func (c claimed) member() bool { return c.BatchID != nil && c.BatchPos != nil && *c.BatchPos >= 0 }

// claim leases up to n ready jobs. A job is ready when it is pending and due,
// or running with an expired lease (its worker died).
func (w *Worker) claim(ctx context.Context, n int) ([]claimed, error) {
	names := w.handlerNames()
	if n <= 0 || len(names) == 0 || len(w.cfg.Queues) == 0 {
		return nil, nil
	}
	if w.q.mysql {
		return w.claimMySQL(ctx, n, names)
	}
	q := w.q
	now := q.now()
	// Placeholders are numbered in the order they appear in the text, which is
	// what both "$n" and "?" dialects need.
	var args []any
	add := func(v any) string { args = append(args, v); return q.ph(len(args)) }
	addAll := func(vs ...string) string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = add(v)
		}
		return strings.Join(out, ", ")
	}
	stmt := "UPDATE graft_jobs SET status = " + add(StateRunning) + ", attempts = attempts + 1, locked_by = " + add(w.id) +
		", locked_until = " + add(now.Add(w.cfg.VisibilityTimeout)) + ", updated_at = " + add(now) +
		" WHERE id IN (SELECT id FROM graft_jobs WHERE queue IN (" + addAll(w.cfg.Queues...) + ") AND name IN (" + addAll(names...) + ")" +
		" AND ((status = " + add(StatePending) + " AND run_at <= " + add(now) + ") OR (status = " + add(StateRunning) + " AND locked_until < " + add(now) + "))" +
		w.notActive(add) +
		" ORDER BY priority DESC, run_at, created_at LIMIT " + add(n) + q.skip + ")" +
		" RETURNING " + claimedCols
	return db.QueryAll[claimed](ctx, q.d, stmt, args...)
}

const claimedCols = "id, name, payload, attempts, max_attempts, request_id, tenant, meta, batch_id, batch_pos"

// claimMySQL is claim for MySQL, which has no UPDATE ... RETURNING and cannot
// update a table it selects from in a subquery. In one transaction it locks
// the ready rows, skipping those other workers hold, leases them and reads
// them back. READ COMMITTED keeps the lock to the rows themselves: under
// REPEATABLE READ InnoDB would also lock the gaps around them and stall
// concurrent enqueues.
func (w *Worker) claimMySQL(ctx context.Context, n int, names []string) ([]claimed, error) {
	q := w.q
	now := q.now()
	var args []any
	add := func(v any) string { args = append(args, v); return q.ph(len(args)) }
	addAll := func(vs ...string) string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = add(v)
		}
		return strings.Join(out, ", ")
	}
	ready := "SELECT id FROM graft_jobs WHERE queue IN (" + addAll(w.cfg.Queues...) + ") AND name IN (" + addAll(names...) + ")" +
		" AND ((status = " + add(StatePending) + " AND run_at <= " + add(now) + ") OR (status = " + add(StateRunning) + " AND locked_until < " + add(now) + "))" +
		w.notActive(add) +
		" ORDER BY priority DESC, run_at, created_at LIMIT " + add(n) + q.skip
	return db.Tx(ctx, q.d, func(ctx context.Context) ([]claimed, error) {
		type idRow struct{ ID string }
		rows, err := db.QueryAll[idRow](ctx, q.d, ready, args...)
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		ids := make([]any, len(rows))
		marks := make([]string, len(rows))
		for i, r := range rows {
			ids[i], marks[i] = r.ID, "?"
		}
		in := " WHERE id IN (" + strings.Join(marks, ", ") + ")"
		lease := append([]any{StateRunning, w.id, now.Add(w.cfg.VisibilityTimeout), now}, ids...)
		if _, err := q.d.Exec(ctx, "UPDATE graft_jobs SET status = ?, attempts = attempts + 1, locked_by = ?, locked_until = ?, updated_at = ?"+in, lease...); err != nil {
			return nil, err
		}
		return db.QueryAll[claimed](ctx, q.d, "SELECT "+claimedCols+" FROM graft_jobs"+in, ids...)
	}, db.Isolation(sql.LevelReadCommitted))
}

// notActive excludes the jobs this worker is executing from a claim. Their
// lease can lapse before the first renewal (a stall right after the claim);
// reclaiming one would run it twice here, and neither run could tell, since
// both hold this worker's id. Another worker may still take it: to it, this
// one looks dead.
func (w *Worker) notActive(add func(any) string) string {
	w.activeMu.Lock()
	defer w.activeMu.Unlock()
	if len(w.active) == 0 {
		return ""
	}
	ids := make([]string, 0, len(w.active))
	for id := range w.active {
		ids = append(ids, add(id))
	}
	return " AND id NOT IN (" + strings.Join(ids, ", ") + ")"
}

func (w *Worker) setActive(id string, on bool) {
	w.activeMu.Lock()
	defer w.activeMu.Unlock()
	if on {
		w.active[id] = struct{}{}
	} else {
		delete(w.active, id)
	}
}

// Run is the poll loop.
func (w *Worker) Run(ctx context.Context) error {
	ctx = graft.Untraced(ctx) // polling and cleanup are not traced; each job gets its own trace
	if w.cfg.Concurrency == 0 {
		w.log.Info("job processing disabled on this instance (jobs.concurrency: 0)")
		<-ctx.Done()
		return nil
	}
	if names := w.handlerNames(); len(names) > 0 {
		w.log.Info("job worker started", "worker", w.id, "concurrency", w.cfg.Concurrency, "queues", w.cfg.Queues, "jobs", names)
	}
	lastClean := time.Time{}
	for ctx.Err() == nil && !w.draining.Load() {
		if time.Since(lastClean) > time.Minute {
			cctx, cancel := context.WithTimeout(ctx, opTimeout(w.cfg))
			w.clean(cctx)
			cancel()
			lastClean = time.Now()
		}
		free := cap(w.slots) - len(w.slots)
		if free > 0 {
			pctx, cancel := context.WithTimeout(ctx, opTimeout(w.cfg))
			rows, err := w.claim(pctx, free)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					w.log.Error("claiming jobs failed", "error", err)
				}
				w.idle(ctx)
				continue
			}
			for _, r := range rows {
				w.setActive(r.ID, true) // before the next claim can see it
				w.slots <- struct{}{}
				w.running.Add(1)
				go w.execute(r)
			}
			if len(rows) > 0 {
				continue // there may be more waiting: ask again straight away
			}
		}
		w.idle(ctx)
	}
	return nil
}

// opTimeout bounds one poll, cleanup or scheduler step. Without a bound, a
// query whose reply is lost (a database host that dies, a network partition)
// is waited for until TCP gives up, about 15 minutes, and the loop does
// nothing meanwhile. A claim that takes longer than a job's lease is useless anyway.
func opTimeout(cfg Config) time.Duration { return min(cfg.VisibilityTimeout, 30*time.Second) }

// idle waits for the poll interval, a freed slot, or shutdown.
func (w *Worker) idle(ctx context.Context) {
	t := time.NewTimer(w.cfg.PollInterval)
	defer t.Stop()
	select {
	case <-t.C:
	case <-w.wake:
	case <-ctx.Done():
	}
}

// Stop drains: no new claims, wait for running jobs until ctx expires, then
// cancel the stragglers and release them.
func (w *Worker) Stop(ctx context.Context) error {
	w.draining.Store(true)
	done := make(chan struct{})
	go func() { w.running.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		w.log.Warn("shutdown deadline reached with jobs still running; cancelling and releasing them")
		w.cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}
	w.cancel()
	return nil
}

func (w *Worker) execute(c claimed) {
	defer func() {
		w.setActive(c.ID, false)
		<-w.slots
		w.running.Done()
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}()
	h := w.handlerFor(c.Name)
	start := time.Now()

	// Claiming counts an attempt, and a job is reclaimed when its lease
	// expires. That happens when its worker died mid-run, but also when the
	// worker could not renew the lease or record the outcome in time (a
	// database stall): such a job may well have run, and runs again
	// (at-least-once). Past its last attempt it gets crashGrace more runs; a
	// job claimed beyond that has outlived every worker that took it (out of
	// memory, a crash in the handler's process) and would take down the next
	// one too. It is dead, through complete, so a batch still advances.
	if c.Attempts > c.MaxAttempts+crashGrace {
		fctx, fcancel := context.WithTimeout(context.WithoutCancel(w.jobCtx), 10*time.Second)
		defer fcancel()
		cause := fmt.Errorf("the job's worker stopped without finishing it %d times (crash or kill during the run); not run again", c.Attempts-1)
		if w.complete(fctx, c, StateDead, cause, time.Time{}) {
			w.m.record(c.Name, outcomeDead, 0)
			w.log.Error("job failed permanently", "job", c.Name, "job_id", c.ID, "error", cause)
		}
		return
	}

	jctx, cancel := context.WithCancel(w.jobCtx)
	defer cancel()
	jctx = graft.WithRequestID(jctx, firstNonEmpty(deref(c.RequestID), "job-"+shortID(c.ID)))
	if t := deref(c.Tenant); t != "" {
		jctx = graft.WithTenant(jctx, t)
	}
	if c.BatchID != nil {
		jctx = context.WithValue(jctx, batchCtxKey{}, *c.BatchID)
	}
	// Continue the trace of whoever enqueued the job, then trace this attempt.
	if m := deref(c.Meta); m != "" {
		var carrier map[string]string
		if json.Unmarshal([]byte(m), &carrier) == nil {
			jctx = graft.ExtractContext(jctx, carrier)
		}
	}
	jctx, span := graft.StartSpan(jctx, graft.SpanConsumer, "job "+c.Name,
		graft.StringAttr("job.name", c.Name), graft.StringAttr("job.id", c.ID), graft.IntAttr("job.attempt", c.Attempts), graft.IntAttr("job.max_attempts", c.MaxAttempts))
	log := w.log.With("job", c.Name, "job_id", c.ID, "attempt", c.Attempts, "of", c.MaxAttempts)

	// Keep the lease alive while the handler runs; if we lose it, stop the job.
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		t := time.NewTicker(w.cfg.VisibilityTimeout / 3)
		defer t.Stop()
		for {
			select {
			case <-jctx.Done():
				return
			case <-t.C:
				// Bounded by the renewal interval: a renewal stuck on a stalled
				// database must not stop the next one noticing a lost lease.
				ectx, ecancel := context.WithTimeout(jctx, w.cfg.VisibilityTimeout/3)
				ok, err := w.extend(ectx, c.ID)
				ecancel()
				if err == nil && !ok {
					log.Warn("lost the lease on a running job; cancelling it")
					cancel()
					return
				}
			}
		}
	}()

	runCtx := jctx
	if h.timeout > 0 {
		var cancelT context.CancelFunc
		runCtx, cancelT = context.WithTimeout(jctx, h.timeout)
		defer cancelT()
	}
	err := safeRun(runCtx, h, []byte(c.Payload))
	span.End(err)
	cancel()
	<-hbDone
	elapsed := time.Since(start)

	// Finalise with a context that survives shutdown: the result must be recorded.
	fctx, fcancel := context.WithTimeout(context.WithoutCancel(jctx), 10*time.Second)
	defer fcancel()

	switch {
	case err == nil:
		if w.complete(fctx, c, StateDone, nil, time.Time{}) {
			w.m.record(c.Name, outcomeSucceeded, elapsed)
			log.Debug("job succeeded", "took", elapsed)
		}
	case w.jobCtx.Err() != nil && jctx.Err() != nil && !isPermanent(err):
		// Forced drain interrupted it: give the attempt back for another worker.
		if w.release(fctx, c.ID) {
			w.m.record(c.Name, outcomeReleased, elapsed)
			log.Info("job interrupted by shutdown; released for another worker")
		}
	case isPermanent(err) || c.Attempts >= c.MaxAttempts:
		if w.complete(fctx, c, StateDead, err, time.Time{}) {
			w.m.record(c.Name, outcomeDead, elapsed)
			log.Error("job failed permanently", "error", err)
		}
	default:
		delay := h.backoff(c.Attempts)
		if w.complete(fctx, c, StatePending, err, w.q.now().Add(delay)) {
			w.m.record(c.Name, outcomeRetried, elapsed)
			log.Warn("job failed; will retry", "error", err, "retry_in", delay.Round(time.Millisecond))
		}
	}
}

// crashGrace is how many runs past max_attempts a job gets when its lease
// keeps expiring before it is marked dead (see execute).
const crashGrace = 2

func safeRun(ctx context.Context, h *handler, payload []byte) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("job panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return h.run(ctx, payload)
}

// complete records an attempt's outcome. For a batch member that has reached
// a final state (done or dead) the outcome and the batch's progression (count
// it, release the next member or apply the failure policy, finish the batch)
// commit in one transaction: a crash can never leave a member finished and its
// successor unreleased. If that transaction fails the job stays running, its
// lease lapses, and it is retried: at-least-once is preserved.
func (w *Worker) complete(ctx context.Context, c claimed, state string, cause error, runAt time.Time) bool {
	if !c.member() || state == StatePending {
		return w.finish(ctx, c.ID, state, cause, runAt, 0)
	}
	var applied bool
	err := w.q.d.Tx(ctx, func(ctx context.Context) error {
		ok, err := w.finishRow(ctx, c.ID, state, cause, runAt)
		if err != nil || !ok {
			return err
		}
		applied = true
		return w.q.advanceBatch(ctx, *c.BatchID, state)
	}, w.q.txOpts()...)
	if err != nil {
		w.log.Error("recording batch job outcome failed", "job_id", c.ID, "batch_id", *c.BatchID, "error", err)
		return false
	}
	if !applied {
		w.log.Warn("job outcome discarded: the lease was lost to another worker", "job_id", c.ID)
	}
	return applied
}

// finish records an attempt's outcome, only if this worker still holds the
// lease. It reports whether the update applied.
func (w *Worker) finish(ctx context.Context, id, state string, cause error, runAt time.Time, _ int) bool {
	n, err := w.finishRow(ctx, id, state, cause, runAt)
	if err != nil {
		w.log.Error("recording job outcome failed", "job_id", id, "error", err)
		return false
	}
	if !n {
		w.log.Warn("job outcome discarded: the lease was lost to another worker", "job_id", id)
	}
	return n
}

func (w *Worker) finishRow(ctx context.Context, id, state string, cause error, runAt time.Time) (bool, error) {
	q := w.q
	now := q.now()
	var lastErr sql.NullString
	if cause != nil {
		lastErr = truncateError(cause)
	}
	set := "status = " + q.ph(1) + ", locked_by = NULL, locked_until = NULL, last_error = " + q.ph(2) + ", updated_at = " + q.ph(3)
	args := []any{state, lastErr, now}
	if state == StatePending {
		set += ", run_at = " + q.ph(4)
		args = append(args, runAt)
	}
	if state != StatePending {
		set += ", unique_key = NULL" // the key is free again once the job is finished
	}
	args = append(args, id, w.id)
	stmt := "UPDATE graft_jobs SET " + set + " WHERE id = " + q.ph(len(args)-1) + " AND locked_by = " + q.ph(len(args)) + " AND status = '" + StateRunning + "'"
	res, err := q.d.Exec(ctx, stmt, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// release returns an interrupted job to the queue without consuming an attempt.
func (w *Worker) release(ctx context.Context, id string) bool {
	q := w.q
	now := q.now()
	res, err := q.d.Exec(ctx, "UPDATE graft_jobs SET status = "+q.ph(1)+", attempts = attempts - 1, run_at = "+q.ph(2)+", locked_by = NULL, locked_until = NULL, updated_at = "+q.ph(3)+
		" WHERE id = "+q.ph(4)+" AND locked_by = "+q.ph(5)+" AND status = '"+StateRunning+"'", StatePending, now, now, id, w.id)
	if err != nil {
		w.log.Error("releasing job failed", "job_id", id, "error", err)
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// extend renews the lease; ok=false means this worker no longer holds it.
func (w *Worker) extend(ctx context.Context, id string) (ok bool, err error) {
	q := w.q
	now := q.now()
	res, err := q.d.Exec(ctx, "UPDATE graft_jobs SET locked_until = "+q.ph(1)+", updated_at = "+q.ph(2)+
		" WHERE id = "+q.ph(3)+" AND locked_by = "+q.ph(4)+" AND status = '"+StateRunning+"'", now.Add(w.cfg.VisibilityTimeout), now, id, w.id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// clean deletes finished and dead jobs past their retention.
func (w *Worker) clean(ctx context.Context) {
	q := w.q
	now := q.now()
	for _, c := range []struct {
		state string
		keep  time.Duration
	}{{StateDone, w.cfg.DoneRetention}, {StateDead, w.cfg.DeadRetention}, {StateCanceled, w.cfg.DeadRetention}} {
		if _, err := q.d.Exec(ctx, "DELETE FROM graft_jobs WHERE status = "+q.ph(1)+" AND updated_at < "+q.ph(2), c.state, now.Add(-c.keep)); err != nil && ctx.Err() == nil {
			w.log.Warn("cleaning old jobs failed", "state", c.state, "error", err)
		}
	}
	// Finished batches follow the same retention: a clean one like a done job,
	// anything else like a dead one.
	for _, c := range []struct {
		cond string
		keep time.Duration
	}{{"status = '" + BatchDone + "'", w.cfg.DoneRetention}, {"status <> '" + BatchDone + "' AND status <> '" + BatchRunning + "'", w.cfg.DeadRetention}} {
		if _, err := q.d.Exec(ctx, "DELETE FROM graft_batches WHERE "+c.cond+" AND finished_at < "+q.ph(1), now.Add(-c.keep)); err != nil && ctx.Err() == nil {
			w.log.Warn("cleaning old batches failed", "error", err)
		}
	}
}

// defaultBackoff: 5s, 10s, 20s ... capped at 1h, with ±20% jitter so retries
// of a mass failure do not arrive in lockstep.
func defaultBackoff(attempt int) time.Duration {
	d := 5 * time.Second * time.Duration(math.Pow(2, float64(min(attempt-1, 20))))
	d = min(d, time.Hour)
	return d + time.Duration((rand.Float64()*0.4-0.2)*float64(d))
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// shortID trims an id for log correlation; ids from other tools may be short.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
