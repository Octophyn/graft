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

// Builder builds test values; *test.Factory[T] is one (test.NewFactory).
type Builder[T any] interface {
	Build(mutate ...func(*T)) T
}

// Create builds a value with b (mutators applied in order), inserts it with
// repo and returns it with its generated ID filled in. An error fails the
// test. Pass the context of Rollback to have it undone:
//
//	dbtest.Rollback(t, d, func(ctx context.Context) {
//	    org := dbtest.Create(t, ctx, orgs, orgFactory)
//	    alice := dbtest.Create(t, ctx, users, userFactory, func(u *User) { u.OrgID = org.ID })
//	    ...
//	})
func Create[T any, ID comparable](t testing.TB, ctx context.Context, repo *db.Repository[T, ID], b Builder[T], mutate ...func(*T)) T {
	t.Helper()
	v := b.Build(mutate...)
	if err := repo.Insert(ctx, &v); err != nil {
		t.Fatalf("dbtest: creating %T: %v", v, err)
	}
	return v
}

// CreateN creates n values as Create does; mutate (optional) receives each
// value's index.
func CreateN[T any, ID comparable](t testing.TB, ctx context.Context, repo *db.Repository[T, ID], b Builder[T], n int, mutate ...func(i int, v *T)) []T {
	t.Helper()
	out := make([]T, n)
	for i := range out {
		out[i] = b.Build(func(v *T) {
			for _, m := range mutate {
				m(i, v)
			}
		})
		if err := repo.Insert(ctx, &out[i]); err != nil {
			t.Fatalf("dbtest: creating %T #%d: %v", out[i], i, err)
		}
	}
	return out
}
