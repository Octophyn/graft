package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Dialect captures the few places where SQL databases differ. Graft ships
// dialects for Postgres (drivers pgx, postgres, pq), MySQL and MariaDB (mysql,
// mariadb) and SQLite (sqlite, sqlite3); implement one only for a database it
// does not know, and register it with RegisterDialect or WithDialect.
//
// The method set is fixed: what every database must answer. A capability is a
// separate interface a dialect may also implement, found with a type assertion:
// AdvisoryLocker (migrations take a cluster-wide lock), SchemaIntrospector
// (schema drift detection) and TransactionalDDL (whether a failed migration's
// schema changes roll back). New capabilities arrive the same way, so a
// dialect written today keeps compiling.
type Dialect interface {
	// Name is the database's name in logs and spans ("postgres").
	Name() string
	// Placeholder returns the bind marker for the n-th argument (1-based).
	Placeholder(n int) string
	// Quote quotes one identifier; a dotted name is quoted part by part.
	Quote(ident string) string
	// SupportsReturning reports INSERT ... RETURNING support.
	SupportsReturning() bool
	// IsRetryable reports whether err is a transient transaction conflict
	// (serialization failure, deadlock, busy database) worth retrying.
	IsRetryable(err error) bool
}

// AdvisoryLocker is implemented by a dialect whose database has a cluster-wide
// lock. Migrations hold it so two instances starting together do not both
// migrate; it is taken on one dedicated connection, so the pool needs at least
// two. A dialect without it migrates without a lock (SQLite: one process).
type AdvisoryLocker interface {
	// AdvisoryLock takes the lock named by key on c and returns its release
	// function. It gives up with an error after timeout; a timeout of 0 or less
	// waits until ctx is done.
	AdvisoryLock(ctx context.Context, c Conn, key int64, timeout time.Duration) (release func() error, err error)
}

// SchemaIntrospector is implemented by a dialect that can describe its schema,
// which turns on drift detection (Migrator.Check). SchemaObjects returns one
// canonical definition string per object, keyed "table:<name>",
// "index:<name>" and so on; equal schemas must give equal strings.
type SchemaIntrospector interface {
	SchemaObjects(ctx context.Context, c Conn) (map[string]string, error)
}

// TransactionalDDL is implemented by a dialect that says whether schema
// changes run inside a transaction and roll back with it. A dialect that does
// not implement it is assumed to (MySQL does not: a failed migration can leave
// part of its DDL applied, and the migrator says so).
type TransactionalDDL interface {
	TransactionalDDL() bool
}

var (
	dialectsMu sync.RWMutex
	dialects   = map[string]Dialect{}
)

// RegisterDialect makes d the dialect of a database/sql driver name, so config
// can select that driver (database.driver). Like sql.Register, the registry is
// per process: call it from an init function or before db.Module starts.
// Registering a name again replaces its dialect. It panics on an empty driver
// name or a nil dialect.
func RegisterDialect(driver string, d Dialect) {
	if driver == "" || d == nil {
		panic("db: RegisterDialect needs a driver name and a dialect")
	}
	dialectsMu.Lock()
	defer dialectsMu.Unlock()
	dialects[driver] = d
}

func dialectFor(driver string) (Dialect, error) {
	dialectsMu.RLock()
	defer dialectsMu.RUnlock()
	if d, ok := dialects[driver]; ok {
		return d, nil
	}
	return nil, fmt.Errorf("db: no dialect for driver %q (known: %s); register one with db.RegisterDialect", driver, knownDialects())
}

func knownDialects() string {
	var names []string
	for n := range dialects {
		names = append(names, n)
	}
	return strings.Join(names, ", ")
}

func init() {
	for _, n := range []string{"pgx", "postgres", "pq"} {
		RegisterDialect(n, postgres{})
	}
	for _, n := range []string{"sqlite", "sqlite3"} {
		RegisterDialect(n, sqlite{})
	}
	for _, n := range []string{"mysql", "mariadb"} {
		RegisterDialect(n, mysql{})
	}
}

func quoteWith(q string, ident string) string {
	parts := strings.Split(ident, ".")
	for i, p := range parts {
		parts[i] = q + strings.ReplaceAll(p, q, q+q) + q
	}
	return strings.Join(parts, ".")
}

type sqlStater interface{ SQLState() string }

type postgres struct{}

func (postgres) Name() string             { return "postgres" }
func (postgres) Placeholder(n int) string { return "$" + strconv.Itoa(n) }
func (postgres) Quote(s string) string    { return quoteWith(`"`, s) }
func (postgres) SupportsReturning() bool  { return true }
func (postgres) IsRetryable(err error) bool {
	var s sqlStater
	if errors.As(err, &s) {
		c := s.SQLState()
		return c == "40001" || c == "40P01" // serialization_failure, deadlock_detected
	}
	return false
}

// AdvisoryLock implements AdvisoryLocker with pg_advisory_lock, polling
// pg_try_advisory_lock when there is a timeout.
func (postgres) AdvisoryLock(ctx context.Context, c Conn, key int64, timeout time.Duration) (func() error, error) {
	release := func() error {
		_, err := c.ExecContext(bg(), "SELECT pg_advisory_unlock($1)", key)
		return err
	}
	if timeout <= 0 {
		if _, err := c.ExecContext(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
			return nil, err
		}
		return release, nil
	}
	deadline := time.Now().Add(timeout)
	for {
		var got bool
		if err := c.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&got); err != nil {
			return nil, err
		}
		if got {
			return release, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("not acquired within %s: another instance is migrating, or one that held the lock is stuck", timeout)
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

type sqlite struct{}

func (sqlite) Name() string            { return "sqlite" }
func (sqlite) Placeholder(int) string  { return "?" }
func (sqlite) Quote(s string) string   { return quoteWith(`"`, s) }
func (sqlite) SupportsReturning() bool { return true }
func (sqlite) IsRetryable(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "database is locked") || strings.Contains(m, "sqlite_busy") || strings.Contains(m, "database table is locked")
}

type mysql struct{}

func (mysql) Name() string            { return "mysql" }
func (mysql) Placeholder(int) string  { return "?" }
func (mysql) Quote(s string) string   { return quoteWith("`", s) }
func (mysql) SupportsReturning() bool { return false }
func (mysql) IsRetryable(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "deadlock found") || strings.Contains(m, "error 1213") || strings.Contains(m, "error 1205")
}

// AdvisoryLock implements AdvisoryLocker with GET_LOCK (a negative wait in
// MySQL means for ever).
func (mysql) AdvisoryLock(ctx context.Context, c Conn, key int64, timeout time.Duration) (func() error, error) {
	name := "graft_migrations_" + strconv.FormatInt(key, 10)
	secs := -1
	if timeout > 0 {
		secs = max(int(timeout.Seconds()), 1)
	}
	var got *int
	if err := c.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, secs).Scan(&got); err != nil {
		return nil, err
	}
	if got == nil || *got != 1 {
		return nil, fmt.Errorf("not acquired within %s: another instance is migrating, or one that held the lock is stuck", timeout)
	}
	return func() error {
		_, err := c.ExecContext(bg(), "SELECT RELEASE_LOCK(?)", name)
		return err
	}, nil
}
