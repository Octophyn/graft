// Package db is Graft's SQL layer: a pooled database/sql connection managed by
// the application lifecycle, context-carried transactions, embedded
// migrations, struct scanning and a generic repository. It works with any
// database/sql driver; import the driver you use (for example
// _ "github.com/jackc/pgx/v5/stdlib") in your main package.
package db

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// ErrNotFound is returned when a single-row lookup finds nothing. It is an
// *errs.Error, so returning it from an endpoint yields a 404 problem, and
// errors.Is(err, db.ErrNotFound) matches it. Wrap it with a more specific
// code when clients should distinguish entities.
var ErrNotFound = errs.NotFound("NOT_FOUND", "record not found")

// IsNotFound reports whether err is (or wraps) ErrNotFound or sql.ErrNoRows.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, stdsql.ErrNoRows)
}

// Conn is the query surface shared by *sql.DB, *sql.Tx and *sql.Conn.
type Conn interface {
	ExecContext(ctx context.Context, query string, args ...any) (stdsql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*stdsql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *stdsql.Row
}

func bg() context.Context { return context.Background() }

// DB is the database component. It is created lazily-connected (no network
// in the constructor), connects and migrates in Start, and closes in Stop.
type DB struct {
	cfg      Config
	pool     *stdsql.DB
	dialect  Dialect
	log      *slog.Logger
	migrator *Migrator
	mode     string // what Start does with migrations: "up", "check" or "off"
	profile  string
	health   *stdsql.DB         // one reserved connection for health checks, so a saturated pool still reports truthfully
	rotator  *rotatingConnector // nil when the application opens connections through its own connector

	namedMu sync.RWMutex
	namedQs map[string]*namedQuery // named queries (LoadQueries), by name
}

// ErrPoolTimeout is returned when no pooled connection became free within
// Config.AcquireTimeout. It is a retryable 503.
var ErrPoolTimeout = errs.Unavailable("DB_POOL_TIMEOUT", "the database is busy, try again shortly")

// New opens the pool. It does not connect; Start does.
//
// Experimental: the parameters follow what the module wires together and may change in a minor release; use Module.
func New(cfg Config, log *slog.Logger, profile string, migrations MigrationSet) (*DB, error) {
	return openDB(cfg, log, profile, migrations, nil)
}

// openDB is New with an optional connector: nil opens connections with
// sql.Open(cfg.Driver, cfg.DSN).
func openDB(cfg Config, log *slog.Logger, profile string, migrations MigrationSet, conn driver.Connector) (*DB, error) {
	dialect, err := dialectFor(cfg.Driver)
	if err != nil {
		return nil, err
	}
	if cfg.MigrateLockTimeout <= 0 {
		cfg.MigrateLockTimeout = 60 * time.Second
	}
	if cfg.AcquireTimeout <= 0 {
		cfg.AcquireTimeout = 3 * time.Second // a Config built by hand, not bound from configuration
	}
	var rotator *rotatingConnector
	if conn == nil {
		// sql.Open's connector, with a DSN that can be rotated (followRotation).
		if rotator, err = newRotatingConnector(cfg.Driver, cfg.DSN); err != nil {
			return nil, fmt.Errorf("db: open %q (is the driver imported?): %w", cfg.Driver, err)
		}
		conn = rotator
	}
	open := func() (*stdsql.DB, error) { return stdsql.OpenDB(conn), nil }
	pool, err := open()
	if err != nil {
		return nil, fmt.Errorf("db: open %q (is the driver imported?): %w", cfg.Driver, err)
	}
	pool.SetMaxOpenConns(cfg.MaxOpenConns)
	pool.SetMaxIdleConns(cfg.MaxIdleConns)
	pool.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	pool.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	health, err := open()
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("db: open %q: %w", cfg.Driver, err)
	}
	health.SetMaxOpenConns(1)
	health.SetMaxIdleConns(1)
	health.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	d := &DB{cfg: cfg, pool: pool, health: health, dialect: dialect, log: log, profile: profile, rotator: rotator}
	d.migrator, err = newMigrator(d, migrations)
	if err != nil {
		_ = pool.Close()
		_ = health.Close()
		return nil, err
	}
	if _, locks := dialect.(AdvisoryLocker); locks && cfg.MaxOpenConns < 2 && cfg.Migrate != "off" && cfg.Migrate != "check" && migrations.FS != nil {
		_ = pool.Close()
		_ = health.Close()
		return nil, fmt.Errorf("db: database.max_open_conns must be at least 2 when migrations run (one connection holds the migration lock)")
	}
	switch {
	case cfg.Migrate == "on" || (cfg.Migrate == "auto" && profile != "prod" && profile != "production"):
		d.mode = "up"
	case cfg.Migrate == "check":
		d.mode = "check"
	default:
		d.mode = "off"
	}
	if dialect.Name() == "mysql" && d.migrator.count() > 0 && !strings.Contains(strings.ToLower(cfg.DSN), "multistatements=true") {
		log.Warn("the MySQL DSN lacks multiStatements=true: a migration file with several statements will fail")
	}
	trackOpen(d)
	return d, nil
}

// Start verifies connectivity (failing startup if the database is down) and
// applies pending migrations when enabled.
func (d *DB) Start(ctx context.Context) error {
	ctx = graft.Untraced(ctx) // startup work is not part of any request's trace
	pctx, cancel := context.WithTimeout(ctx, d.cfg.PingTimeout)
	defer cancel()
	if err := d.pool.PingContext(pctx); err != nil {
		return fmt.Errorf("db: cannot reach %s database: %w", d.dialect.Name(), err)
	}
	d.log.Info("database connected", "driver", d.cfg.Driver, "max_open", d.cfg.MaxOpenConns)
	if err := d.startMigrations(ctx); err != nil {
		return err
	}
	return d.verifyQueries(ctx) // after migrations, so the queries see the schema they were written for
}

// startMigrations does what the migrate setting asks of the migrations.
func (d *DB) startMigrations(ctx context.Context) error {
	if d.migrator.count() == 0 {
		return nil
	}
	switch d.mode {
	case "up":
		_, err := d.migrator.Up(ctx) // logs each migration it applies
		return err
	case "check":
		rep, err := d.migrator.Check(ctx)
		if err != nil {
			return err
		}
		if err := rep.Err(); err != nil {
			return fmt.Errorf("%w (database.migrate is \"check\": migrate first, e.g. `graft migrate up`)", err)
		}
		for _, p := range rep.Problems {
			d.log.Warn("migration check", "problem", p.Error())
		}
	default:
		// Not migrating, but say so when the database is behind or off: a replica
		// that starts against the wrong schema should not do so silently.
		rep, _ := d.migrator.Check(ctx)
		if rep.Pending > 0 {
			d.log.Warn("migrations are pending and this instance does not apply them", "pending", rep.Pending)
		}
		for _, p := range rep.Problems {
			d.log.Warn("migration check", "problem", p.Error())
		}
	}
	return nil
}

// Stop closes the pool.
func (d *DB) Stop(context.Context) error { return d.Close() }

// Close closes the connection pools, as Stop does. It is safe to call more
// than once, and lets a failed startup release a database it opened (the
// application calls it for every component that implements io.Closer).
func (d *DB) Close() error {
	trackClose(d)
	_ = d.health.Close()
	return d.pool.Close()
}

// Pool returns the underlying *sql.DB, as an escape hatch. Prefer the DB
// methods, which participate in context transactions.
func (d *DB) Pool() *stdsql.DB { return d.pool }

// Dialect returns the SQL dialect.
func (d *DB) Dialect() Dialect { return d.dialect }

// Migrator returns the migration runner.
func (d *DB) Migrator() *Migrator { return d.migrator }

// Ping checks connectivity (for health checks).
func (d *DB) Ping(ctx context.Context) error { return d.pool.PingContext(ctx) }

// Stats returns pool statistics (for metrics).
func (d *DB) Stats() stdsql.DBStats { return d.pool.Stats() }

// poolTimeout is ErrPoolTimeout with a Retry-After header (web.WriteError honours Headers()).
type poolTimeout struct{ err *errs.Error }

func (e poolTimeout) Error() string { return e.err.Error() }
func (e poolTimeout) Unwrap() error { return e.err }
func (poolTimeout) Headers() http.Header {
	return http.Header{"Retry-After": []string{"1"}}
}

// admit bounds the wait for a pooled connection. While the pool has free
// connections (or the call joins a transaction) it costs one stats read; when
// every connection is in use it queues for one for at most AcquireTimeout and
// fails with ErrPoolTimeout, so a stalled database turns into fast 503s rather
// than requests that hang until their own deadline.
func (d *DB) admit(ctx context.Context) error {
	if st := txFrom(ctx); st != nil && st.db == d {
		return nil
	}
	if d.pool.Stats().InUse < d.cfg.MaxOpenConns {
		return nil
	}
	actx, cancel := context.WithTimeout(ctx, d.cfg.AcquireTimeout)
	defer cancel()
	c, err := d.pool.Conn(actx)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return poolTimeout{ErrPoolTimeout.Wrap(err)}
		}
		return err
	}
	return c.Close() // straight back to the pool; the real call follows
}

// conn is the transaction in ctx if there is one, else the pool.
func (d *DB) conn(ctx context.Context) Conn {
	if st := txFrom(ctx); st != nil && st.db == d {
		return st.tx
	}
	return d.pool
}

// Exec runs a statement, inside the context's transaction when present.
func (d *DB) Exec(ctx context.Context, query string, args ...any) (stdsql.Result, error) {
	if err := d.admit(ctx); err != nil {
		return nil, err
	}
	ctx, span := d.span(ctx, query)
	res, err := d.conn(ctx).ExecContext(ctx, query, args...)
	span.End(err)
	return res, err
}

// Query runs a query. The caller must close the rows.
func (d *DB) Query(ctx context.Context, query string, args ...any) (*stdsql.Rows, error) {
	if err := d.admit(ctx); err != nil {
		return nil, err
	}
	ctx, span := d.span(ctx, query)
	rows, err := d.conn(ctx).QueryContext(ctx, query, args...)
	span.End(err) // covers issuing the query and receiving the first result, not iterating the rows
	return rows, err
}

// QueryRow runs a query expected to return one row. Like Exec, Query and Tx it
// gives up with ErrPoolTimeout when no pooled connection frees within
// Config.AcquireTimeout; the error is returned by Row.Scan and Row.Err.
func (d *DB) QueryRow(ctx context.Context, query string, args ...any) *Row {
	if err := d.admit(ctx); err != nil {
		return &Row{err: err}
	}
	ctx, span := d.span(ctx, query)
	row := d.conn(ctx).QueryRowContext(ctx, query, args...)
	span.End(row.Err())
	return &Row{row: row}
}

// Row is the result of DB.QueryRow: a *sql.Row, or the error that kept the
// query from being issued (for example ErrPoolTimeout). Its methods match
// *sql.Row, so code that chains .Scan(...) is unaffected.
type Row struct {
	row *stdsql.Row
	err error
}

// Scan copies the columns of the row into dest, as sql.Row.Scan does. It
// returns sql.ErrNoRows when the query returned no row.
func (r *Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return r.row.Scan(dest...)
}

// Err returns the error, if any, that Scan would return, without consuming the row.
func (r *Row) Err() error {
	if r.err != nil {
		return r.err
	}
	return r.row.Err()
}

type noSpan struct{}

func (noSpan) SetName(string)         {}
func (noSpan) SetAttrs(...graft.Attr) {}
func (noSpan) End(error)              {}

// span starts a client span for a statement when tracing is on. The statement
// text carries placeholders, never argument values, so no data leaks into traces.
func (d *DB) span(ctx context.Context, query string) (context.Context, graft.Span) {
	if !graft.TracingEnabled() {
		return ctx, noSpan{}
	}
	op := operation(query)
	return graft.StartSpan(ctx, graft.SpanClient, op,
		graft.StringAttr("db.system", d.dialect.Name()), graft.StringAttr("db.operation.name", op), graft.StringAttr("db.query.text", truncate(query, 500)))
}

// operation returns the SQL verb ("SELECT", "INSERT", ...) of a statement.
func operation(q string) string {
	q = strings.TrimSpace(q)
	end := strings.IndexAny(q, " \t\r\n(")
	if end < 0 {
		end = len(q)
	}
	if end == 0 {
		return "SQL"
	}
	return strings.ToUpper(q[:end])
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// HealthName implements graft.HealthChecker.
func (d *DB) HealthName() string { return "database" }

// HealthCheck implements graft.HealthChecker: the actuator includes the
// database in readiness automatically.
// It uses a reserved connection, so it answers truthfully (and quickly) while
// the main pool is saturated: a busy database is not a down database. Pool
// pressure shows in the db_pool_* metrics instead.
func (d *DB) HealthCheck(ctx context.Context) error { return d.health.PingContext(ctx) }

// Metrics implements graft.MetricsSource: connection pool statistics.
func (d *DB) Metrics() []graft.MetricSample {
	st := d.pool.Stats()
	l := map[string]string{"driver": d.cfg.Driver}
	g := func(name, help string, v float64) graft.MetricSample {
		return graft.MetricSample{Name: name, Help: help, Kind: graft.Gauge, Labels: l, Value: v}
	}
	c := func(name, help string, v float64) graft.MetricSample {
		return graft.MetricSample{Name: name, Help: help, Kind: graft.Counter, Labels: l, Value: v}
	}
	out := []graft.MetricSample{
		g("db_pool_max_open_connections", "Maximum number of open connections.", float64(st.MaxOpenConnections)),
		g("db_pool_open_connections", "Open connections, in use and idle.", float64(st.OpenConnections)),
		g("db_pool_in_use_connections", "Connections currently in use.", float64(st.InUse)),
		g("db_pool_idle_connections", "Idle connections.", float64(st.Idle)),
		c("db_pool_wait_total", "Times a caller had to wait for a connection.", float64(st.WaitCount)),
		c("db_pool_wait_seconds_total", "Total time callers spent waiting for a connection.", st.WaitDuration.Seconds()),
		c("db_pool_closed_max_idle_total", "Connections closed because of the idle limit.", float64(st.MaxIdleClosed)),
		c("db_pool_closed_max_lifetime_total", "Connections closed because of the lifetime limit.", float64(st.MaxLifetimeClosed)),
	}
	if ms := d.migrator.state.Load(); ms != nil {
		out = append(out,
			g("db_migrations_pending", "Migrations this build ships that are not applied.", float64(ms.pending)),
			g("db_migrations_problems", "Error-level migration problems: edited, missing, out-of-order or dirty migrations.", float64(ms.errors)),
			g("db_migrations_warnings", "Migration warnings: schema drift, edited down files.", float64(ms.warnings)),
			g("db_migrations_dirty", "Migrations left dirty by an interrupted or failed run.", float64(ms.dirty)))
	}
	return append(out, d.namedMetrics()...)
}
