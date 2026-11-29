package jobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// Job states.
const (
	StatePending = "pending"
	StateRunning = "running"
	StateDone    = "done"
	StateDead    = "dead" // out of attempts, or failed permanently; kept for inspection

	// StateWaiting is a batch member not yet released to run (a sequential
	// batch, or a parallel one with a MaxParallel cap); StateCanceled is a
	// batch member that was cancelled before it ran. Neither is ever claimed.
	StateWaiting  = "waiting"
	StateCanceled = "canceled"
)

const jobsDDL = `CREATE TABLE IF NOT EXISTS graft_jobs (
	id           VARCHAR(32)  PRIMARY KEY,
	queue        VARCHAR(64)  NOT NULL,
	name         VARCHAR(128) NOT NULL,
	payload      TEXT         NOT NULL,
	status       VARCHAR(16)  NOT NULL,
	attempts     INTEGER      NOT NULL DEFAULT 0,
	max_attempts INTEGER      NOT NULL,
	run_at       TIMESTAMP    NOT NULL,
	locked_by    VARCHAR(64),
	locked_until TIMESTAMP,
	last_error   TEXT,
	unique_key   VARCHAR(255) UNIQUE,
	request_id   VARCHAR(64),
	tenant       VARCHAR(64),
	meta         TEXT,
	batch_id     VARCHAR(32),
	batch_pos    INTEGER,
	created_at   TIMESTAMP    NOT NULL,
	updated_at   TIMESTAMP    NOT NULL
)`

const batchesDDL = `CREATE TABLE IF NOT EXISTS graft_batches (
	id            VARCHAR(32)  PRIMARY KEY,
	name          VARCHAR(128) NOT NULL,
	max_parallel  INTEGER      NOT NULL,
	on_failure    VARCHAR(16)  NOT NULL,
	status        VARCHAR(16)  NOT NULL,
	total         INTEGER      NOT NULL,
	succeeded     INTEGER      NOT NULL DEFAULT 0,
	dead          INTEGER      NOT NULL DEFAULT 0,
	canceled      INTEGER      NOT NULL DEFAULT 0,
	ok_name       VARCHAR(128),
	ok_payload    TEXT,
	ok_queue      VARCHAR(64),
	ok_attempts   INTEGER,
	fail_name     VARCHAR(128),
	fail_payload  TEXT,
	fail_queue    VARCHAR(64),
	fail_attempts INTEGER,
	unique_key    VARCHAR(255) UNIQUE,
	created_at    TIMESTAMP    NOT NULL,
	updated_at    TIMESTAMP    NOT NULL,
	finished_at   TIMESTAMP
)`

const (
	jobsIndexDDL      = `CREATE INDEX IF NOT EXISTS graft_jobs_ready ON graft_jobs (status, run_at)`
	jobsBatchIndexDDL = `CREATE INDEX IF NOT EXISTS graft_jobs_batch ON graft_jobs (batch_id, status, batch_pos)`
	schedulesDDL      = `CREATE TABLE IF NOT EXISTS graft_schedules (name VARCHAR(128) PRIMARY KEY, last_tick TIMESTAMP NOT NULL)`
	maxErrorLength    = 2000
	postgresSkipLock  = " FOR UPDATE SKIP LOCKED"
	supportedDialects = "postgres and sqlite"
)

// Queue enqueues jobs and manages the jobs tables. It is a lifecycle
// component: at startup it checks the database dialect and (optionally)
// creates the tables.
type Queue struct {
	d    *db.DB
	cfg  Config
	log  *slog.Logger
	now  func() time.Time
	skip string   // dialect-specific row-locking suffix for the claim query
	m    *Metrics // optional; batch outcomes are counted here
}

// NewQueue builds the queue. It rejects databases it cannot claim jobs from
// safely: the claim needs UPDATE ... RETURNING (and SKIP LOCKED for many
// concurrent workers), which Postgres and SQLite provide.
func NewQueue(d *db.DB, cfg Config, log *slog.Logger) (*Queue, error) {
	skip, err := lockClause(d.Dialect().Name())
	if err != nil {
		return nil, err
	}
	return &Queue{d: d, cfg: cfg, log: log, now: func() time.Time { return time.Now().UTC() }, skip: skip}, nil
}

// lockClause returns the row-locking suffix for the claim query, or an error
// for dialects the claim cannot be done safely on.
func lockClause(dialect string) (string, error) {
	switch dialect {
	case "postgres":
		return postgresSkipLock, nil // concurrent workers skip rows others have locked
	case "sqlite":
		return "", nil // SQLite serialises writers, so no hint is needed (or accepted)
	}
	return "", fmt.Errorf("jobs: the %s dialect is not supported (supported: %s)", dialect, supportedDialects)
}

// Start creates the tables when auto_migrate is on.
func (q *Queue) Start(ctx context.Context) error {
	ctx = graft.Untraced(ctx)
	if !q.cfg.AutoMigrate {
		return nil
	}
	for _, ddl := range []string{jobsDDL, jobsIndexDDL, schedulesDDL, batchesDDL} {
		if _, err := q.d.Exec(ctx, ddl); err != nil {
			return fmt.Errorf("jobs: creating tables: %w", err)
		}
	}
	// Tables created by an older version lack some columns: the
	// trace-propagation one, then the batch ones.
	for _, c := range []struct{ col, ddl string }{
		{"meta", "TEXT"},
		{"batch_id", "VARCHAR(32)"},
		{"batch_pos", "INTEGER"},
	} {
		if _, err := q.d.Exec(ctx, "SELECT "+c.col+" FROM graft_jobs WHERE 1 = 0"); err != nil {
			if _, err := q.d.Exec(ctx, "ALTER TABLE graft_jobs ADD COLUMN "+c.col+" "+c.ddl); err != nil {
				return fmt.Errorf("jobs: upgrading graft_jobs: %w", err)
			}
		}
	}
	if _, err := q.d.Exec(ctx, jobsBatchIndexDDL); err != nil { // after the columns exist
		return fmt.Errorf("jobs: creating tables: %w", err)
	}
	return nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (q *Queue) ph(n int) string { return q.d.Dialect().Placeholder(n) }

// phs returns "$1, $2, ..." starting at from for count placeholders.
func (q *Queue) phs(from, count int) string {
	out := make([]string, count)
	for i := range out {
		out[i] = q.ph(from + i)
	}
	return strings.Join(out, ", ")
}

func (q *Queue) enqueue(ctx context.Context, name string, payload []byte, o enqueueOpts) (string, error) {
	if o.maxAttempts <= 0 {
		o.maxAttempts = q.cfg.MaxAttempts
	}
	now := q.now()
	runAt := now.Add(o.delay)
	if !o.runAt.IsZero() {
		runAt = o.runAt.UTC()
	}
	// The producer span is the parent of the job's span, so a trace runs from the
	// request that enqueued the work to the worker that did it.
	ctx, span := graft.StartSpan(ctx, graft.SpanProducer, "enqueue "+name, graft.StringAttr("job.name", name), graft.StringAttr("job.queue", o.queue))
	var spanErr error
	defer func() { span.End(spanErr) }()
	var unique, reqID, tenant, meta any
	if carrier := graft.InjectContext(ctx); len(carrier) > 0 {
		if b, err := json.Marshal(carrier); err == nil {
			meta = string(b)
		}
	}
	if o.unique != "" {
		unique = o.unique
	}
	if v := graft.RequestID(ctx); v != "" {
		reqID = v
	}
	if v := graft.TenantFrom(ctx); v != "" {
		tenant = v
	}
	var batchID, batchPos any
	if o.batchID != "" {
		batchID, batchPos = o.batchID, o.batchPos
	}
	id := newID()
	stmt := "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, unique_key, request_id, tenant, meta, batch_id, batch_pos, created_at, updated_at) VALUES (" +
		q.phs(1, 16) + ")"
	if o.unique != "" {
		stmt += " ON CONFLICT (unique_key) DO NOTHING"
	}
	res, err := q.d.Exec(ctx, stmt, id, o.queue, name, string(payload), StatePending, 0, o.maxAttempts, runAt, unique, reqID, tenant, meta, batchID, batchPos, now, now)
	if err != nil {
		spanErr = err
		return "", fmt.Errorf("jobs: enqueue %s: %w", name, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return "", ErrDuplicate
	}
	return id, nil
}

// Info describes a stored job (for inspection and admin tools).
type Info struct {
	ID          string
	Queue       string
	Name        string
	Status      string
	Attempts    int
	MaxAttempts int
	RunAt       time.Time
	LastError   *string
	CreatedAt   time.Time
	// BatchID is set for a batch member (and a batch's callback job).
	BatchID *string
}

const infoCols = "id, queue, name, status, attempts, max_attempts, run_at, last_error, batch_id, created_at"

// Stats returns the number of jobs per state.
func (q *Queue) Stats(ctx context.Context) (map[string]int, error) {
	type row struct {
		Status string
		N      int
	}
	rows, err := db.QueryAll[row](ctx, q.d, "SELECT status, COUNT(*) AS n FROM graft_jobs GROUP BY status")
	if err != nil {
		return nil, err
	}
	out := map[string]int{StatePending: 0, StateRunning: 0, StateDone: 0, StateDead: 0, StateWaiting: 0, StateCanceled: 0}
	for _, r := range rows {
		out[r.Status] = r.N
	}
	return out, nil
}

// Dead lists jobs that ran out of attempts (newest first).
func (q *Queue) Dead(ctx context.Context, limit int) ([]Info, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return db.QueryAll[Info](ctx, q.d, "SELECT "+infoCols+" FROM graft_jobs WHERE status = "+q.ph(1)+" ORDER BY updated_at DESC LIMIT "+q.ph(2), StateDead, limit)
}

// Get returns one job, or db.ErrNotFound.
func (q *Queue) Get(ctx context.Context, id string) (Info, error) {
	return db.QueryOne[Info](ctx, q.d, "SELECT "+infoCols+" FROM graft_jobs WHERE id = "+q.ph(1), id)
}

// Retry puts a dead job back in the queue with a fresh attempt budget.
//
// A batch member is retried with RetryBatch, which keeps the batch's counts
// and ordering right; Retry on one returns ErrBatchMember.
func (q *Queue) Retry(ctx context.Context, id string) error {
	if err := q.refuseMember(ctx, id); err != nil {
		return err
	}
	now := q.now()
	res, err := q.d.Exec(ctx, "UPDATE graft_jobs SET status = "+q.ph(1)+", attempts = 0, run_at = "+q.ph(2)+", locked_by = NULL, locked_until = NULL, updated_at = "+q.ph(3)+
		" WHERE id = "+q.ph(4)+" AND status = "+q.ph(5), StatePending, now, now, id, StateDead)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return db.ErrNotFound
	}
	return nil
}

// Delete removes a job in any state. A batch member cannot be deleted on its
// own (ErrBatchMember): cancel or delete the batch.
func (q *Queue) Delete(ctx context.Context, id string) error {
	if err := q.refuseMember(ctx, id); err != nil {
		return err
	}
	res, err := q.d.Exec(ctx, "DELETE FROM graft_jobs WHERE id = "+q.ph(1), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return db.ErrNotFound
	}
	return nil
}

func truncateError(err error) sql.NullString {
	s := err.Error()
	if len(s) > maxErrorLength {
		s = s[:maxErrorLength] + "…"
	}
	return sql.NullString{String: s, Valid: true}
}
