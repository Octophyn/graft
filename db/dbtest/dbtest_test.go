package dbtest_test

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/db/dbtest"
)

var migrations = db.MigrationSet{Dir: "m", FS: fstest.MapFS{
	"m/001_kv.up.sql": {Data: []byte("CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT);")},
}}

func count(t *testing.T, d *db.DB, ctx context.Context) int {
	t.Helper()
	var n int
	if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM kv").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNewIsMigratedAndIsolated(t *testing.T) {
	a, b := dbtest.New(t, migrations), dbtest.New(t, migrations)
	if _, err := a.Exec(context.Background(), "INSERT INTO kv VALUES ('a','1')"); err != nil {
		t.Fatalf("migrations must be applied: %v", err)
	}
	if count(t, a, context.Background()) != 1 || count(t, b, context.Background()) != 0 {
		t.Fatal("every call is its own database")
	}
}

func TestRollbackLeavesNothingBehind(t *testing.T) {
	d := dbtest.New(t, migrations)
	var hook bool
	dbtest.Rollback(t, d, func(ctx context.Context) {
		if _, err := d.Exec(ctx, "INSERT INTO kv VALUES ('x','1')"); err != nil {
			t.Fatal(err)
		}
		// Code under test that opens its own transaction joins this one...
		if err := d.Tx(ctx, func(ctx context.Context) error {
			db.AfterCommit(ctx, func(context.Context) { hook = true })
			_, err := d.Exec(ctx, "INSERT INTO kv VALUES ('y','2')")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if n := count(t, d, ctx); n != 2 {
			t.Fatalf("the test sees its own writes: %d", n)
		}
	})
	if n := count(t, d, context.Background()); n != 0 {
		t.Fatalf("everything is rolled back: %d rows", n)
	}
	if hook {
		t.Fatal("AfterCommit callbacks must not run for a rolled-back test")
	}
}
