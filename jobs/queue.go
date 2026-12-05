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
	priority     INTEGER      NOT NULL DEFAULT 0,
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
	jobsClaimIndexDDL = `CREATE INDEX IF NOT EXISTS graft_jobs_claim ON graft_jobs (status, priority, run_at)`
	schedulesDDL      = `CREATE TABLE IF NOT EXISTS graft_schedules (name VARCHAR(128) PRIMARY KEY, last_tick TIMESTAMP NOT NULL)`
	maxErrorLength    = 2000
	skipLocked        = " FOR UPDATE SKIP LOCKED"
	supportedDialects = "postgres, mysql (8.0.1 or later) and sqlite"
)

// mysqlDDL adapts the table definitions to MySQL: DATETIME(6) keeps the
// microseconds leases and run times compare on (MySQL's TIMESTAMP drops them
// and ends in 2038), and LONGTEXT lifts TEXT's 64 KiB limit off payloads.
func mysqlDDL(ddl string) string {
	ddl = strings.ReplaceAll(ddl, "TIMESTAMP", "DATETIME(6)")
	return strings.ReplaceAll(ddl, " TEXT", " LONGTEXT")
}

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
	// mysql: MySQL has no UPDATE ... RETURNING, no ON CONFLICT and no
	// CREATE INDEX IF NOT EXISTS, so those statements take another form.
	mysql bool
}

// NewQueue builds the queue. It rejects databases it cannot claim jobs from
// safely: concurrent workers need SKIP LOCKED (Postgres, MySQL 8.0.1 or
// later), or a database that serialises writers (SQLite).
func NewQueue(d *db.DB, cfg Config, log *slog.Logger) (*Queue, error) {
	name := d.Dialect().Name()
	skip, err := lockClause(name)
	if err != nil {
		return nil, err
	}
	return &Queue{d: d, cfg: cfg, log: log, now: func() time.Time { return time.Now().UTC() }, skip: skip, mysql: name == "mysql"}, nil
}

// lockClause returns the row-locking suffix for the claim query, or an error
// for dialects the claim cannot be done safely on.
func lockClause(dialect string) (string, error) {
	switch dialect {
	case "postgres", "mysql":
		return skipLocked, nil // concurrent workers skip rows others have locked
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
	for _, ddl := range []string{jobsDDL, schedulesDDL, batchesDDL} {
		if q.mysql {
			ddl = mysqlDDL(ddl)
		}
		if _, err := q.d.Exec(ctx, ddl); err != nil && !q.tableExists(ctx, ddl) {
			return fmt.Errorf("jobs: creating tables: %w", err)
		}
	}
	if err := q.createIndex(ctx, "graft_jobs_ready", jobsIndexDDL); err != nil {
		return err
	}
	// Tables created by an older version lack some columns: the
	// trace-propagation one, the batch ones, then priority.
	text := "TEXT"
	if q.mysql {
		text = "LONGTEXT"
	}
	for _, c := range []struct{ col, ddl string }{
		{"meta", text},
		{"batch_id", "VARCHAR(32)"},
		{"batch_pos", "INTEGER"},
		{"priority", "INTEGER NOT NULL DEFAULT 0"},
	} {
		has := func() bool {
			_, err := q.d.Exec(ctx, "SELECT "+c.col+" FROM graft_jobs WHERE 1 = 0")
			return err == nil
		}
		if !has() {
			// Instances upgrading together race here: if the ALTER fails because
			// another one added the column meanwhile, that is fine.
			if _, err := q.d.Exec(ctx, "ALTER TABLE graft_jobs ADD COLUMN "+c.col+" "+c.ddl); err != nil && !has() {
				return fmt.Errorf("jobs: upgrading graft_jobs: %w", err)
			}
		}
	}
	if err := q.createIndex(ctx, "graft_jobs_batch", jobsBatchIndexDDL); err != nil { // after the columns exist
		return err
	}
	return q.createIndex(ctx, "graft_jobs_claim", jobsClaimIndexDDL)
}

// txOpts are the options of the jobs' own transactions: retried on a
// serialisation conflict or deadlock, and on MySQL run at READ COMMITTED,
// where InnoDB locks the rows a statement changes and not the gaps around
// them, so batch members finishing at the same moment do not deadlock on
// each other's index ranges. A transaction the caller already opened is
// joined as it is.
func (q *Queue) txOpts() []db.TxOption {
	if q.mysql {
		return []db.TxOption{db.Retry(3), db.Isolation(sql.LevelReadCommitted)}
	}
	return []db.TxOption{db.Retry(3)}
}

// createIndex runs a CREATE INDEX IF NOT EXISTS statement. MySQL has no IF NOT
// EXISTS for indexes: there the index is looked up first.
//
// Instances starting together race on these statements (Postgres can fail one
// with a duplicate key on its catalog, MySQL with a duplicate key name): a
// failure is fine if the index exists afterwards.
func (q *Queue) createIndex(ctx context.Context, name, ddl string) error {
	if q.mysql {
		ok, err := q.indexExists(ctx, name)
		if err != nil {
			return fmt.Errorf("jobs: looking up index %s: %w", name, err)
		}
		if ok {
			return nil
		}
		ddl = strings.Replace(ddl, " IF NOT EXISTS", "", 1)
	}
	if _, err := q.d.Exec(ctx, ddl); err != nil {
		if ok, _ := q.indexExists(ctx, name); !ok {
			return fmt.Errorf("jobs: creating index %s: %w", name, err)
		}
	}
	return nil
}

// indexExists reports whether the named index exists on graft_jobs.
func (q *Queue) indexExists(ctx context.Context, name string) (bool, error) {
	type row struct{ N int }
	var stmt string
	switch q.d.Dialect().Name() {
	case "mysql":
		stmt = "SELECT COUNT(*) AS n FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'graft_jobs' AND index_name = " + q.ph(1)
	case "postgres":
		stmt = "SELECT COUNT(*) AS n FROM pg_indexes WHERE schemaname = current_schema() AND indexname = " + q.ph(1)
	default:
		stmt = "SELECT COUNT(*) AS n FROM sqlite_master WHERE type = 'index' AND name = " + q.ph(1)
	}
	r, err := db.QueryOne[row](ctx, q.d, stmt, name)
	return err == nil && r.N > 0, err
}

// tableExists reports whether the table a CREATE TABLE statement creates
// exists (another instance may have created it at the same moment).
func (q *Queue) tableExists(ctx context.Context, ddl string) bool {
	name := strings.Fields(strings.TrimPrefix(ddl, "CREATE TABLE IF NOT EXISTS "))[0]
	_, err := q.d.Exec(ctx, "SELECT 1 FROM "+name+" WHERE 1 = 0")
	return err == nil
}

// duplicateUnique reports whether err is MySQL refusing a second row with the
// same unique_key (error 1062). MySQL takes a plain INSERT and this check
// where Postgres and SQLite take ON CONFLICT DO NOTHING: unlike Postgres, a
// failed statement does not abort the transaction around it, and unlike
// counting affected rows it does not depend on the clientFoundRows setting.
func duplicateUnique(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Error 1062") && strings.Contains(msg, "unique_key")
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
	stmt := "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, unique_key, request_id, tenant, meta, batch_id, batch_pos, priority, created_at, updated_at) VALUES (" +
		q.phs(1, 17) + ")"
	if o.unique != "" && !q.mysql {
		stmt += " ON CONFLICT (unique_key) DO NOTHING"
	}
	res, err := q.d.Exec(ctx, stmt, id, o.queue, name, string(payload), StatePending, 0, o.maxAttempts, runAt, unique, reqID, tenant, meta, batchID, batchPos, o.priority, now, now)
	if o.unique != "" && q.mysql && duplicateUnique(err) {
		return "", ErrDuplicate
	}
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
	// Priority orders due jobs on a queue (higher first; see Priority).
	Priority int
}

const infoCols = "id, queue, name, status, attempts, max_attempts, run_at, last_error, batch_id, priority, created_at"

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
