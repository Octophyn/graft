package dbtest_test

import (
	"context"
	"fmt"
	"strings"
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

type org struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

type member struct {
	ID    int64  `db:"id"`
	OrgID int64  `db:"org_id"`
	Email string `db:"email"`
}

// seqBuilder is a minimal Builder (test.Factory is the usual one).
type seqBuilder[T any] struct {
	n     int
	build func(n int) T
}

func (b *seqBuilder[T]) Build(mutate ...func(*T)) T {
	b.n++
	v := b.build(b.n)
	for _, m := range mutate {
		m(&v)
	}
	return v
}

var relMigrations = db.MigrationSet{Dir: "m", FS: fstest.MapFS{
	"m/001_orgs.up.sql": {Data: []byte(`CREATE TABLE orgs (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL);
CREATE TABLE members (id INTEGER PRIMARY KEY AUTOINCREMENT, org_id INTEGER NOT NULL REFERENCES orgs(id), email TEXT NOT NULL UNIQUE);`)},
}}

func TestCreateWithRelatedRecords(t *testing.T) {
	d := dbtest.New(t, relMigrations)
	orgs, err := db.NewRepository[org, int64](d, "orgs")
	if err != nil {
		t.Fatal(err)
	}
	members, err := db.NewRepository[member, int64](d, "members")
	if err != nil {
		t.Fatal(err)
	}
	orgF := &seqBuilder[org]{build: func(n int) org { return org{Name: fmt.Sprintf("org-%d", n)} }}
	memberF := &seqBuilder[member]{build: func(n int) member { return member{Email: fmt.Sprintf("m%d@example.com", n)} }}

	dbtest.Rollback(t, d, func(ctx context.Context) {
		acme := dbtest.Create(t, ctx, orgs, orgF, func(o *org) { o.Name = "acme" })
		if acme.ID == 0 || acme.Name != "acme" {
			t.Fatalf("the generated id is filled in: %+v", acme)
		}
		ms := dbtest.CreateN(t, ctx, members, memberF, 3, func(i int, m *member) { m.OrgID = acme.ID })
		if len(ms) != 3 || ms[2].ID == 0 || ms[0].Email == ms[1].Email || ms[1].OrgID != acme.ID {
			t.Fatalf("%+v", ms)
		}
		if n, err := members.Count(ctx); err != nil || n != 3 {
			t.Fatalf("%d %v", n, err)
		}
	})
	if n, _ := members.Count(context.Background()); n != 0 {
		t.Fatalf("rolled back: %d", n)
	}

	// A failed insert fails the test, naming the type.
	dbtest.Create(t, context.Background(), members, memberF, func(m *member) { m.Email = "dup@example.com" })
	ft := &fatalT{TB: t}
	func() {
		defer func() { _ = recover() }()
		dbtest.Create(ft, context.Background(), members, memberF, func(m *member) { m.Email = "dup@example.com" })
	}()
	if !strings.Contains(ft.msg, "dbtest: creating dbtest_test.member") {
		t.Fatalf("message: %q", ft.msg)
	}
}

// fatalT records Fatalf instead of failing the real test.
type fatalT struct {
	testing.TB
	msg string
}

func (f *fatalT) Helper() {}

func (f *fatalT) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	panic("fatal")
}
