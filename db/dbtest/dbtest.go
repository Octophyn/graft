// Package dbtest has database helpers for tests.
package dbtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"

	_ "modernc.org/sqlite" // pure-Go driver: no cgo, no server
)

var seq atomic.Int64

// New returns a started database backed by a private in-memory SQLite, with
// the given migrations applied, closed when the test ends. Each call is an
// independent database, so tests that use it can run in parallel.
//
// SQLite is for fast logic tests; run the same tests against your production
// database (Postgres, MySQL) where behaviour differs.
func New(t testing.TB, migrations ...db.MigrationSet) *db.DB {
	t.Helper()
	var set db.MigrationSet
	if len(migrations) > 0 {
		set = migrations[0]
	}
	cfg := db.Config{
		Driver: "sqlite", DSN: fmt.Sprintf("file:dbtest%d?mode=memory&cache=shared", seq.Add(1)),
		MaxOpenConns: 4, MaxIdleConns: 4, PingTimeout: time.Second, Migrate: "on",
		ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour,
	}
	d, err := db.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test", set)
	if err != nil {
		t.Fatalf("dbtest: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("dbtest: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d
}

var errRollback = errors.New("dbtest: rolled back on purpose")

// Rollback runs fn inside a transaction and always rolls it back, so a test can
// write whatever it likes to a shared database and leave nothing behind. Every
// DB and Repository call made with fn's context joins the transaction, and
// db.AfterCommit callbacks never run.
//
// Code under test that opens an independent transaction (db.RequiresNew)
// commits outside this one and is not undone.
func Rollback(t testing.TB, d *db.DB, fn func(ctx context.Context)) {
	t.Helper()
	err := d.Tx(context.Background(), func(ctx context.Context) error {
		fn(ctx)
		return errRollback
	})
	if err != nil && !errors.Is(err, errRollback) {
		t.Fatalf("dbtest: %v", err)
	}
}
