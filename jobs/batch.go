package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// A batch is a group of jobs created together and tracked as one unit.
//
//	b := jobs.NewBatch("import-42", jobs.Sequential())
//	ImportRow.AddTo(b, Row{N: 1})
//	ImportRow.AddTo(b, Row{N: 2})
//	Notify.OnBatchComplete(b, Done{Import: 42})
//	id, err := b.Enqueue(ctx, q)
//
// The mode decides how members run:
//
//   - Parallel (the default): every member is available at once and any worker
//     may run any of them, in no particular order. MaxParallel(n) caps how many
//     are in flight at a time so a large batch does not starve other work.
//   - Sequential: one member at a time, in the order they were added. The next
//     member is released only when the previous one has finished (done or dead),
//     in the same transaction that records the outcome, so even with many
//     workers a member never starts before its predecessor is complete.
//     Sequential is MaxParallel(1).
//
// What happens when a member runs out of attempts is the failure policy:
// HaltOnFailure (the default for Sequential) cancels the members that have not
// started; ContinueOnFailure (the default for Parallel) lets the rest run and
// reports the batch as failed at the end. A member that is waiting to retry
// still holds its place: the next member waits for it.
//
// Delivery is at-least-once, as for single jobs: a member may run again after
// a crash, so handlers must be idempotent.

// Batch statuses.
const (
	BatchRunning  = "running"  // members still pending, waiting or running
	BatchDone     = "done"     // every member succeeded
	BatchFailed   = "failed"   // finished, but a member died or was cancelled by the failure policy
	BatchCanceled = "canceled" // cancelled with CancelBatch
)

// Batch modes, as reported by BatchInfo.Mode.
const (
	ModeParallel   = "parallel"
	ModeSequential = "sequential"
)

// FailurePolicy decides what a batch does when a member runs out of attempts.
type FailurePolicy string

const (
	// ContinueOnFailure lets the remaining members run; the batch ends as failed.
	ContinueOnFailure FailurePolicy = "continue"
	// HaltOnFailure cancels the members that have not started. Members already
	// running finish normally. The batch ends as failed.
	HaltOnFailure FailurePolicy = "halt"
)

// Batch limits and errors.
const (
	// MaxBatchSize is the most members one batch may hold.
	MaxBatchSize = 100_000
	insertChunk  = 50 // members per INSERT: 50 rows x 15 columns stays under SQLite's 999-variable limit
)

var (
	// ErrEmptyBatch is returned by Enqueue for a batch with no members.
	ErrEmptyBatch = errors.New("jobs: a batch needs at least one job")
	// ErrBatchTooLarge is returned by Enqueue past MaxBatchSize.
	ErrBatchTooLarge = errors.New("jobs: batch is too large")
	// ErrBatchMember is returned when Retry or Delete is called on a job that
	// belongs to a batch; use RetryBatch, CancelBatch or DeleteBatch.
	ErrBatchMember = errors.New("jobs: the job belongs to a batch; use the batch operations")
	// ErrNothingToRetry is returned by RetryBatch when the batch is not
	// finished as failed or canceled, or has no dead or cancelled members left.
	ErrNothingToRetry = errors.New("jobs: the batch has nothing to retry")
)

// Batch is a group of jobs being assembled. Build it with NewBatch and the
// AddTo / OnBatchComplete / OnBatchFailure methods of Job, then call Enqueue.
// It is not safe for concurrent use.
type Batch struct {
	name        string
	maxParallel int // 0 = unlimited
	policy      FailurePolicy
	key         string
	items       []batchItem
	ok, fail    *callback
	err         error // first error while assembling, reported by Enqueue
}

type batchItem struct {
	name    string
	payload []byte
	o       enqueueOpts
}

type callback struct {
	name     string
	payload  []byte
	queue    string
	attempts int
}

// BatchOption configures a batch.
type BatchOption func(*Batch)

// Parallel runs the members concurrently, on any workers, in no order. It is
// the default.
func Parallel() BatchOption { return func(b *Batch) { b.maxParallel = 0 } }

// Sequential runs the members one at a time, in the order they were added.
func Sequential() BatchOption { return func(b *Batch) { b.maxParallel = 1 } }

// MaxParallel runs at most n members at a time, in the order they were added
// (n = 1 is Sequential; n <= 0 means no limit).
func MaxParallel(n int) BatchOption {
	return func(b *Batch) {
		if n < 0 {
			n = 0
		}
		b.maxParallel = n
	}
}

// OnFailure sets the failure policy, overriding the default for the mode.
func OnFailure(p FailurePolicy) BatchOption { return func(b *Batch) { b.policy = p } }

// BatchKey makes creating the batch idempotent: while a batch with this key
// is still running, creating another returns ErrDuplicate. The key is freed
// when the batch finishes. The scheduler uses this to skip a tick while the
// previous batch is still running.
func BatchKey(key string) BatchOption { return func(b *Batch) { b.key = key } }

// NewBatch starts a batch. The name is a label for inspection (it need not be
// unique).
func NewBatch(name string, opts ...BatchOption) *Batch {
	b := &Batch{name: name}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Len returns the number of members added so far.
func (b *Batch) Len() int { return len(b.items) }

func (b *Batch) fail1(err error) {
	if b.err == nil {
		b.err = err
	}
}

// AddTo appends a member to the batch (members run in the order added when the
// batch is sequential). Per-job options apply to that member; Unique is not
// supported in a batch (use BatchKey). A payload that cannot be encoded is
// reported by the batch's Enqueue. It returns b for chaining.
func (j Job[T]) AddTo(b *Batch, payload T, opts ...EnqueueOption) *Batch {
	o := enqueueOpts{queue: j.def.queue, maxAttempts: j.def.maxAttempts, priority: j.def.priority}
	for _, opt := range opts {
		opt(&o)
	}
	if o.unique != "" {
		b.fail1(fmt.Errorf("jobs: Unique is not supported for batch members (%s); use BatchKey on the batch", j.name))
		return b
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		b.fail1(fmt.Errorf("jobs: encoding %s payload: %w", j.name, err))
		return b
	}
	b.items = append(b.items, batchItem{name: j.name, payload: raw, o: o})
	return b
}

// AddEach appends one member per payload, in order.
func (j Job[T]) AddEach(b *Batch, payloads []T, opts ...EnqueueOption) *Batch {
	for _, p := range payloads {
		j.AddTo(b, p, opts...)
	}
	return b
}

// OnBatchComplete registers this job to be enqueued, with payload, once every
// member of the batch has succeeded. It runs exactly once per completion. Read
// the batch id inside the handler with BatchID(ctx). Only one such callback
// per batch; a second replaces the first.
func (j Job[T]) OnBatchComplete(b *Batch, payload T) *Batch {
	b.ok = j.callback(b, payload)
	return b
}

// OnBatchFailure registers this job to be enqueued once the batch has finished
// as failed or canceled. Same rules as OnBatchComplete.
func (j Job[T]) OnBatchFailure(b *Batch, payload T) *Batch {
	b.fail = j.callback(b, payload)
	return b
}

func (j Job[T]) callback(b *Batch, payload T) *callback {
	raw, err := json.Marshal(payload)
	if err != nil {
		b.fail1(fmt.Errorf("jobs: encoding %s payload: %w", j.name, err))
		return nil
	}
	return &callback{name: j.name, payload: raw, queue: j.def.queue, attempts: j.def.maxAttempts}
}

type batchCtxKey struct{}

// BatchID returns the id of the batch the running job belongs to (a member, or
// a completion/failure callback), or "" for an ordinary job.
func BatchID(ctx context.Context) string {
	id, _ := ctx.Value(batchCtxKey{}).(string)
	return id
}

// Enqueue stores the batch and its members atomically, joining the current
// transaction if ctx carries one (db.Tx), otherwise using its own. It returns
// the batch id. Options override those given to NewBatch. A repeated BatchKey
// returns ErrDuplicate.
func (b *Batch) Enqueue(ctx context.Context, q *Queue, opts ...BatchOption) (string, error) {
	c := *b // options apply to a copy, so one Batch can be enqueued with different keys
	for _, o := range opts {
		o(&c)
	}
	switch {
	case c.err != nil:
		return "", c.err
	case len(c.items) == 0:
		return "", ErrEmptyBatch
	case len(c.items) > MaxBatchSize:
		return "", fmt.Errorf("%w: %d jobs (max %d)", ErrBatchTooLarge, len(c.items), MaxBatchSize)
	}
	switch c.policy {
	case "":
		c.policy = ContinueOnFailure
		if c.maxParallel == 1 {
			c.policy = HaltOnFailure
		}
	case ContinueOnFailure, HaltOnFailure:
	default:
		return "", fmt.Errorf("jobs: unknown failure policy %q", c.policy)
	}

	ctx, span := graft.StartSpan(ctx, graft.SpanProducer, "enqueue batch "+c.name,
		graft.StringAttr("job.batch", c.name), graft.IntAttr("job.batch_size", len(c.items)), graft.StringAttr("job.batch_mode", c.mode()))
	var spanErr error
	defer func() { span.End(spanErr) }()

	var meta, reqID, tenant any
	if carrier := graft.InjectContext(ctx); len(carrier) > 0 {
		if raw, err := json.Marshal(carrier); err == nil {
			meta = string(raw)
		}
	}
	if v := graft.RequestID(ctx); v != "" {
		reqID = v
	}
	if v := graft.TenantFrom(ctx); v != "" {
		tenant = v
	}

	id, now := newID(), q.now()
	okName, okPayload, okQueue, okAttempts := c.ok.columns()
	failName, failPayload, failQueue, failAttempts := c.fail.columns()
	var duplicate bool
	err := q.d.Tx(ctx, func(ctx context.Context) error {
		var key any
		if c.key != "" {
			key = c.key
		}
		onConflict := " ON CONFLICT (unique_key) DO NOTHING"
		if q.mysql {
			onConflict = "" // a duplicate is error 1062, which leaves MySQL's transaction usable
		}
		res, err := q.d.Exec(ctx, "INSERT INTO graft_batches (id, name, max_parallel, on_failure, status, total, ok_name, ok_payload, ok_queue, ok_attempts, fail_name, fail_payload, fail_queue, fail_attempts, unique_key, created_at, updated_at) VALUES ("+
			q.phs(1, 17)+")"+onConflict,
			id, c.name, c.maxParallel, string(c.policy), BatchRunning, len(c.items),
			okName, okPayload, okQueue, okAttempts, failName, failPayload, failQueue, failAttempts,
			key, now, now)
		if c.key != "" && q.mysql && duplicateUnique(err) {
			duplicate = true
			return nil
		}
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			duplicate = true // not an error return: that would poison a transaction the caller owns
			return nil
		}
		window := len(c.items)
		if c.maxParallel > 0 {
			window = min(c.maxParallel, window)
		}
		for start := 0; start < len(c.items); start += insertChunk {
			end := min(start+insertChunk, len(c.items))
			var (
				rows []string
				args []any
			)
			for i := start; i < end; i++ {
				it := c.items[i]
				if it.o.maxAttempts <= 0 {
					it.o.maxAttempts = q.cfg.MaxAttempts
				}
				runAt := now.Add(it.o.delay)
				if !it.o.runAt.IsZero() {
					runAt = it.o.runAt.UTC()
				}
				status := StateWaiting
				if i < window {
					status = StatePending
				}
				rows = append(rows, "("+q.phs(len(args)+1, 16)+")")
				args = append(args, newID(), it.o.queue, it.name, string(it.payload), status, 0, it.o.maxAttempts, runAt, reqID, tenant, meta, id, i, it.o.priority, now, now)
			}
			if _, err := q.d.Exec(ctx, "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, request_id, tenant, meta, batch_id, batch_pos, priority, created_at, updated_at) VALUES "+strings.Join(rows, ", "), args...); err != nil {
				return err
			}
		}
		return nil
	}, q.txOpts()...)
	if err != nil {
		spanErr = err
		return "", fmt.Errorf("jobs: enqueue batch %s: %w", c.name, err)
	}
	if duplicate {
		return "", ErrDuplicate
	}
	return id, nil
}

func (b *Batch) mode() string {
	if b.maxParallel == 1 {
		return ModeSequential
	}
	return ModeParallel
}

// columns returns the callback as column values; a nil callback is all NULLs.
func (c *callback) columns() (name, payload, queue, attempts any) {
	if c == nil {
		return nil, nil, nil, nil
	}
	return c.name, string(c.payload), c.queue, c.attempts
}

// ---- inspection and admin

// BatchInfo describes a stored batch.
type BatchInfo struct {
	ID          string
	Name        string
	Mode        string        // ModeParallel or ModeSequential
	MaxParallel int           // 0 = unlimited
	OnFailure   FailurePolicy // the policy in force
	Status      string        // BatchRunning, BatchDone, BatchFailed or BatchCanceled
	Total       int
	Succeeded   int
	Dead        int // members that ran out of attempts
	Canceled    int // members cancelled before they ran
	CreatedAt   time.Time
	FinishedAt  *time.Time // nil while running
}

// Remaining is the number of members not yet finished or cancelled.
func (i BatchInfo) Remaining() int { return i.Total - i.Succeeded - i.Dead - i.Canceled }

type batchRow struct {
	ID           string
	Name         string
	MaxParallel  int
	OnFailure    string
	Status       string
	Total        int
	Succeeded    int
	Dead         int
	Canceled     int
	OkName       *string
	OkPayload    *string
	OkQueue      *string
	OkAttempts   *int
	FailName     *string
	FailPayload  *string
	FailQueue    *string
	FailAttempts *int
	CreatedAt    time.Time
	FinishedAt   *time.Time
}

const batchCols = "id, name, max_parallel, on_failure, status, total, succeeded, dead, canceled, ok_name, ok_payload, ok_queue, ok_attempts, fail_name, fail_payload, fail_queue, fail_attempts, created_at, finished_at"

func (r batchRow) info() BatchInfo {
	mode := ModeParallel
	if r.MaxParallel == 1 {
		mode = ModeSequential
	}
	return BatchInfo{ID: r.ID, Name: r.Name, Mode: mode, MaxParallel: r.MaxParallel, OnFailure: FailurePolicy(r.OnFailure), Status: r.Status,
		Total: r.Total, Succeeded: r.Succeeded, Dead: r.Dead, Canceled: r.Canceled, CreatedAt: r.CreatedAt, FinishedAt: r.FinishedAt}
}

// GetBatch returns one batch, or db.ErrNotFound.
func (q *Queue) GetBatch(ctx context.Context, id string) (BatchInfo, error) {
	r, err := db.QueryOne[batchRow](ctx, q.d, "SELECT "+batchCols+" FROM graft_batches WHERE id = "+q.ph(1), id)
	if err != nil {
		return BatchInfo{}, err
	}
	return r.info(), nil
}

// Batches lists batches, newest first. status filters by BatchRunning,
// BatchDone, BatchFailed or BatchCanceled ("" for all).
func (q *Queue) Batches(ctx context.Context, status string, limit int) ([]BatchInfo, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	stmt, args := "SELECT "+batchCols+" FROM graft_batches", []any{}
	if status != "" {
		stmt += " WHERE status = " + q.ph(1)
		args = append(args, status)
	}
	stmt += " ORDER BY created_at DESC LIMIT " + q.ph(len(args)+1)
	rows, err := db.QueryAll[batchRow](ctx, q.d, stmt, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	out := make([]BatchInfo, len(rows))
	for i, r := range rows {
		out[i] = r.info()
	}
	return out, nil
}

// BatchJobs lists a batch's members in the order they were added (at most
// limit; the default is 1000 and the cap 10000).
func (q *Queue) BatchJobs(ctx context.Context, id string, limit int) ([]Info, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	return db.QueryAll[Info](ctx, q.d, "SELECT "+infoCols+" FROM graft_jobs WHERE batch_id = "+q.ph(1)+" AND batch_pos >= 0 ORDER BY batch_pos LIMIT "+q.ph(2), id, limit)
}

// refuseMember returns ErrBatchMember if the job is a batch member.
func (q *Queue) refuseMember(ctx context.Context, id string) error {
	type row struct {
		BatchPos *int
	}
	rows, err := db.QueryAll[row](ctx, q.d, "SELECT batch_pos FROM graft_jobs WHERE id = "+q.ph(1), id)
	if err != nil {
		return err
	}
	if len(rows) == 1 && rows[0].BatchPos != nil && *rows[0].BatchPos >= 0 {
		return ErrBatchMember
	}
	return nil
}

// CancelBatch stops a running batch: members that have not started are
// cancelled, members already running finish normally. The batch ends as
// canceled and its failure callback, if any, is enqueued. Cancelling a batch
// that is already finished is a no-op; an unknown id returns db.ErrNotFound.
func (q *Queue) CancelBatch(ctx context.Context, id string) error {
	var missing bool
	err := q.d.Tx(ctx, func(ctx context.Context) error {
		rows, err := q.updateBatch(ctx, "UPDATE graft_batches SET status = "+q.ph(1)+", updated_at = "+q.ph(2)+
			" WHERE id = "+q.ph(3)+" AND status = "+q.ph(4), id, BatchCanceled, q.now(), id, BatchRunning)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			_, err := q.GetBatch(ctx, id)
			missing = errors.Is(err, db.ErrNotFound)
			if missing {
				return nil
			}
			return err // nil when the batch exists but is already finished
		}
		row := rows[0]
		n, err := q.cancelOpen(ctx, id)
		if err != nil {
			return err
		}
		if err := q.addCanceled(ctx, &row, n); err != nil {
			return err
		}
		return q.settle(ctx, &row)
	}, q.txOpts()...)
	if err != nil {
		return err
	}
	if missing {
		return db.ErrNotFound
	}
	return nil
}

// RetryBatch gives a batch that finished as failed or canceled another go: its
// dead and cancelled members get a fresh attempt budget and run again under the
// batch's mode and failure policy (members that succeeded are not re-run). The
// batch's callbacks fire again when it next finishes. It returns
// ErrNothingToRetry if there is nothing to retry and db.ErrNotFound for an
// unknown id.
func (q *Queue) RetryBatch(ctx context.Context, id string) error {
	var missing, nothing bool
	err := q.d.Tx(ctx, func(ctx context.Context) error {
		// Lock the batch row first, like every other batch operation.
		rows, err := q.updateBatch(ctx, "UPDATE graft_batches SET updated_at = "+q.ph(1)+
			" WHERE id = "+q.ph(2)+" AND status IN ("+q.ph(3)+", "+q.ph(4)+") AND finished_at IS NOT NULL", id, q.now(), id, BatchFailed, BatchCanceled)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			_, err := q.GetBatch(ctx, id)
			if errors.Is(err, db.ErrNotFound) {
				missing = true
				return nil
			}
			nothing = true
			return err
		}
		row := rows[0]
		now := q.now()
		res, err := q.d.Exec(ctx, "UPDATE graft_jobs SET status = "+q.ph(1)+", attempts = 0, run_at = "+q.ph(2)+", last_error = NULL, locked_by = NULL, locked_until = NULL, updated_at = "+q.ph(3)+
			" WHERE batch_id = "+q.ph(4)+" AND batch_pos >= 0 AND status IN ("+q.ph(5)+", "+q.ph(6)+")", StateWaiting, now, now, id, StateDead, StateCanceled)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			nothing = true
			return nil
		}
		// Rows past retention may be gone, so the new total is what we can see.
		if _, err := q.d.Exec(ctx, "UPDATE graft_batches SET status = "+q.ph(1)+", finished_at = NULL, dead = 0, canceled = 0, total = succeeded + "+q.ph(2)+", updated_at = "+q.ph(3)+" WHERE id = "+q.ph(4),
			BatchRunning, int(n), now, id); err != nil {
			return err
		}
		window := int(n)
		if row.MaxParallel > 0 {
			window = min(row.MaxParallel, window)
		}
		return q.releaseWaiting(ctx, id, window)
	}, q.txOpts()...)
	switch {
	case err != nil:
		return err
	case missing:
		return db.ErrNotFound
	case nothing:
		return ErrNothingToRetry
	}
	return nil
}

// DeleteBatch removes a batch and all its members, in any state. Members that
// are running keep running, but their outcome is no longer tracked.
func (q *Queue) DeleteBatch(ctx context.Context, id string) error {
	var missing bool
	err := q.d.Tx(ctx, func(ctx context.Context) error {
		res, err := q.d.Exec(ctx, "DELETE FROM graft_batches WHERE id = "+q.ph(1), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			missing = true
			return nil
		}
		_, err = q.d.Exec(ctx, "DELETE FROM graft_jobs WHERE batch_id = "+q.ph(1), id)
		return err
	}, q.txOpts()...)
	if err != nil {
		return err
	}
	if missing {
		return db.ErrNotFound
	}
	return nil
}

// ---- progression (called inside the transaction that records a member's outcome)

// updateBatch runs an UPDATE of the batch row id (stmt ends with its WHERE
// clause) and returns the row as updated, or nothing when the WHERE clause
// matched no row. MySQL has no UPDATE ... RETURNING: there the row, locked by
// the update until the transaction ends, is read back.
func (q *Queue) updateBatch(ctx context.Context, stmt, id string, args ...any) ([]batchRow, error) {
	if !q.mysql {
		return db.QueryAll[batchRow](ctx, q.d, stmt+" RETURNING "+batchCols, args...)
	}
	res, err := q.d.Exec(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	// Every statement here changes updated_at, so the rows changed and the rows
	// matched are the same, whatever the driver's clientFoundRows setting.
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	return db.QueryAll[batchRow](ctx, q.d, "SELECT "+batchCols+" FROM graft_batches WHERE id = "+q.ph(1), id)
}

// advanceBatch is the heart of batches. It runs in the same transaction as the
// member's terminal update, and every step is serialised by the lock the first
// statement takes on the batch row: it counts the outcome, applies the failure
// policy or releases the next waiting member, and finishes the batch (once)
// when nothing is left.
func (q *Queue) advanceBatch(ctx context.Context, batchID, outcome string) error {
	col := "succeeded"
	if outcome == StateDead {
		col = "dead"
	}
	rows, err := q.updateBatch(ctx, "UPDATE graft_batches SET "+col+" = "+col+" + 1, updated_at = "+q.ph(1)+
		" WHERE id = "+q.ph(2), batchID, q.now(), batchID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil // the batch was deleted; the member's own outcome still stands
	}
	row := rows[0]
	if row.Status == BatchRunning {
		if outcome == StateDead && FailurePolicy(row.OnFailure) == HaltOnFailure {
			n, err := q.cancelOpen(ctx, batchID)
			if err != nil {
				return err
			}
			if err := q.addCanceled(ctx, &row, n); err != nil {
				return err
			}
		} else if err := q.releaseWaiting(ctx, batchID, 1); err != nil {
			return err
		}
	}
	return q.settle(ctx, &row)
}

// cancelOpen cancels the members that have not started.
func (q *Queue) cancelOpen(ctx context.Context, batchID string) (int, error) {
	res, err := q.d.Exec(ctx, "UPDATE graft_jobs SET status = "+q.ph(1)+", locked_by = NULL, locked_until = NULL, updated_at = "+q.ph(2)+
		" WHERE batch_id = "+q.ph(3)+" AND batch_pos >= 0 AND status IN ("+q.ph(4)+", "+q.ph(5)+")", StateCanceled, q.now(), batchID, StateWaiting, StatePending)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (q *Queue) addCanceled(ctx context.Context, row *batchRow, n int) error {
	if n == 0 {
		return nil
	}
	row.Canceled += n
	_, err := q.d.Exec(ctx, "UPDATE graft_batches SET canceled = canceled + "+q.ph(1)+" WHERE id = "+q.ph(2), n, row.ID)
	return err
}

// releaseWaiting makes the next n waiting members (lowest position first)
// pending; n <= 0 releases them all. A member keeps its own run_at, so a
// delayed member stays delayed after release.
func (q *Queue) releaseWaiting(ctx context.Context, batchID string, n int) error {
	if q.mysql {
		// MySQL has no LIMIT in an IN subquery, but updates in order with a limit.
		stmt := "UPDATE graft_jobs SET status = ?, updated_at = ? WHERE batch_id = ? AND batch_pos >= 0 AND status = ? ORDER BY batch_pos"
		args := []any{StatePending, q.now(), batchID, StateWaiting}
		if n > 0 {
			stmt += " LIMIT ?"
			args = append(args, n)
		}
		_, err := q.d.Exec(ctx, stmt, args...)
		return err
	}
	stmt := "UPDATE graft_jobs SET status = " + q.ph(1) + ", updated_at = " + q.ph(2) + " WHERE status = " + q.ph(3) + " AND id IN (SELECT id FROM graft_jobs WHERE batch_id = " + q.ph(4) +
		" AND batch_pos >= 0 AND status = " + q.ph(5) + " ORDER BY batch_pos"
	args := []any{StatePending, q.now(), StateWaiting, batchID, StateWaiting}
	if n > 0 {
		stmt += " LIMIT " + q.ph(6)
		args = append(args, n)
	}
	_, err := q.d.Exec(ctx, stmt+")", args...)
	return err
}

// settle finishes the batch if every member is accounted for. The update is
// guarded by finished_at IS NULL, so the callback is enqueued by exactly one
// transaction.
func (q *Queue) settle(ctx context.Context, row *batchRow) error {
	if row.FinishedAt != nil || row.Succeeded+row.Dead+row.Canceled < row.Total {
		return nil
	}
	status := row.Status
	if status != BatchCanceled {
		status = BatchDone
		if row.Dead > 0 || row.Canceled > 0 {
			status = BatchFailed
		}
	}
	now := q.now()
	res, err := q.d.Exec(ctx, "UPDATE graft_batches SET status = "+q.ph(1)+", finished_at = "+q.ph(2)+", unique_key = NULL, updated_at = "+q.ph(2+1)+
		" WHERE id = "+q.ph(4)+" AND finished_at IS NULL", status, now, now, row.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	name, payload, queue, attempts := row.OkName, row.OkPayload, row.OkQueue, row.OkAttempts
	if status != BatchDone {
		name, payload, queue, attempts = row.FailName, row.FailPayload, row.FailQueue, row.FailAttempts
	}
	if name != nil {
		o := enqueueOpts{queue: "default", batchID: row.ID, batchPos: -1}
		if queue != nil && *queue != "" {
			o.queue = *queue
		}
		if attempts != nil {
			o.maxAttempts = *attempts
		}
		if _, err := q.enqueue(ctx, *name, []byte(deref(payload)), o); err != nil {
			return err
		}
	}
	db.AfterCommit(ctx, func(context.Context) { q.m.recordBatch(status) })
	return nil
}
