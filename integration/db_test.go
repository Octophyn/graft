package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Octophyn/graft/db"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// engine describes one real database the db module is checked against.
type engine struct {
	name, driver, env string
	serial            string // auto-increment primary key column
	text              string // large text column
	ts                string // timestamp column type
}

var engines = []engine{
	{"postgres", "pgx", "GRAFT_IT_PG_DSN", "BIGSERIAL PRIMARY KEY", "TEXT", "TIMESTAMPTZ"},
	{"mysql", "mysql", "GRAFT_IT_MYSQL_DSN", "BIGINT AUTO_INCREMENT PRIMARY KEY", "TEXT", "DATETIME(6)"},
}

var seq atomic.Int64

func forEachEngine(t *testing.T, fn func(t *testing.T, e engine, dsn string)) {
	for _, e := range engines {
		t.Run(e.name, func(t *testing.T) { fn(t, e, need(t, e.env)) })
	}
}

func (e engine) cfg(dsn string) db.Config {
	return db.Config{Driver: e.driver, DSN: dsn, MaxOpenConns: 16, MaxIdleConns: 16, PingTimeout: 5 * time.Second,
		Migrate: "off", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour}
}

// open returns a started database with the given migrations applied.
func (e engine) open(t testing.TB, dsn string, set db.MigrationSet, mod ...func(*db.Config)) *db.DB {
	t.Helper()
	cfg := e.cfg(dsn)
	if len(set.Dir) > 0 {
		cfg.Migrate = "on"
	}
	for _, m := range mod {
		m(&cfg)
	}
	d, err := db.New(cfg, quiet, "test", set)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d
}

// table returns a unique table name and drops it when the test ends.
func (e engine) table(t testing.TB, d *db.DB, ddl string) string {
	t.Helper()
	name := fmt.Sprintf("it_%d_%d", time.Now().UnixNano()%1e9, seq.Add(1))
	if _, err := d.Exec(context.Background(), strings.ReplaceAll(ddl, "{t}", name)); err != nil {
		t.Fatalf("create table: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(context.Background(), "DROP TABLE IF EXISTS "+name) })
	return name
}

// isolated creates a private schema (Postgres) or database (MySQL), so a test
// that looks at the migration history is not disturbed by another one, and
// returns a DSN that points at it.
func (e engine) isolated(t testing.TB, dsn string) string {
	t.Helper()
	admin := e.open(t, dsn, db.MigrationSet{})
	name := fmt.Sprintf("it_%d_%d", time.Now().UnixNano()%1e9, seq.Add(1))
	ctx := context.Background()
	switch e.name {
	case "postgres":
		if _, err := admin.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE") })
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "search_path=" + name
	default:
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP DATABASE "+name) })
		return strings.Replace(dsn, ")/graft", ")/"+name, 1)
	}
}

func migFS(files map[string]string) db.MigrationSet {
	m := fstest.MapFS{}
	for n, c := range files {
		m["migrations/"+n] = &fstest.MapFile{Data: []byte(c)}
	}
	return db.MigrationSet{FS: m, Dir: "migrations"}
}

func count(t testing.TB, d *db.DB, table string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type note struct {
	ID        int64
	Title     string
	Body      *string
	CreatedAt time.Time
}

func TestRepositoryCRUD(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, ctx := e.open(t, dsn, db.MigrationSet{}), context.Background()
		tbl := e.table(t, d, `CREATE TABLE {t} (id `+e.serial+`, title VARCHAR(200) NOT NULL, body `+e.text+`, created_at `+e.ts+` NOT NULL)`)
		r, err := db.NewRepository[note, int64](d, tbl)
		if err != nil {
			t.Fatal(err)
		}
		body := "héllo ✓ 日本語"
		at := time.Now().UTC().Truncate(time.Microsecond)
		n := note{Title: "first", Body: &body, CreatedAt: at}
		if err := r.Insert(ctx, &n); err != nil || n.ID == 0 {
			t.Fatalf("insert must fill the generated id: %v %+v", err, n)
		}
		got, err := r.FindByID(ctx, n.ID)
		if err != nil || got.Title != "first" || got.Body == nil || *got.Body != body || !got.CreatedAt.Equal(at) {
			t.Fatalf("round trip (utf-8, null, time): %v %+v want %v", err, got, at)
		}
		n2 := note{Title: "second", CreatedAt: at}
		if err := r.Save(ctx, &n2); err != nil {
			t.Fatal(err)
		}
		if g, _ := r.FindByID(ctx, n2.ID); g.Body != nil {
			t.Fatal("NULL must map to nil")
		}
		n.Title = "renamed"
		if err := r.Save(ctx, &n); err != nil {
			t.Fatal(err)
		}
		if g, _ := r.FindByID(ctx, n.ID); g.Title != "renamed" {
			t.Fatalf("%+v", g)
		}
		if err := r.Update(ctx, note{ID: 1 << 40, Title: "x", CreatedAt: at}); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("updating a missing row: %v", err)
		}
		if c, _ := r.Count(ctx); c != 2 {
			t.Fatalf("count %d", c)
		}
		if page, _ := r.Find(ctx, db.Page{Limit: 1, Offset: 1}); len(page) != 1 {
			t.Fatalf("%+v", page)
		}
		if err := r.Delete(ctx, n.ID); err != nil {
			t.Fatal(err)
		}
		if err := r.Delete(ctx, n.ID); !errors.Is(err, db.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

func TestTransactions(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, ctx := e.open(t, dsn, db.MigrationSet{}), context.Background()
		tbl := e.table(t, d, `CREATE TABLE {t} (k VARCHAR(50) PRIMARY KEY) `+engineSuffix(e))
		put := func(ctx context.Context, k string) error {
			_, err := d.Exec(ctx, "INSERT INTO "+tbl+" (k) VALUES ("+d.Dialect().Placeholder(1)+")", k)
			return err
		}
		keys := func() string {
			rows, err := d.Query(ctx, "SELECT k FROM "+tbl+" ORDER BY k")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var ks []string
			for rows.Next() {
				var k string
				_ = rows.Scan(&k)
				ks = append(ks, k)
			}
			return strings.Join(ks, ",")
		}
		reset := func() { _, _ = d.Exec(ctx, "DELETE FROM "+tbl) }

		t.Run("commit and rollback", func(t *testing.T) {
			reset()
			if err := d.Tx(ctx, func(ctx context.Context) error { return put(ctx, "a") }); err != nil {
				t.Fatal(err)
			}
			boom := errors.New("boom")
			if err := d.Tx(ctx, func(ctx context.Context) error { _ = put(ctx, "b"); return boom }); !errors.Is(err, boom) {
				t.Fatal(err)
			}
			if k := keys(); k != "a" {
				t.Fatalf("only the committed row remains: %q", k)
			}
		})
		t.Run("panic rolls back", func(t *testing.T) {
			reset()
			func() {
				defer func() { _ = recover() }()
				_ = d.Tx(ctx, func(ctx context.Context) error { _ = put(ctx, "p"); panic("x") })
			}()
			if k := keys(); k != "" {
				t.Fatalf("a panic must roll back: %q", k)
			}
		})
		t.Run("nested savepoint", func(t *testing.T) {
			reset()
			err := d.Tx(ctx, func(ctx context.Context) error {
				_ = put(ctx, "outer")
				if err := d.Tx(ctx, func(ctx context.Context) error {
					_ = put(ctx, "inner")
					return put(ctx, "outer") // duplicate key
				}, db.Nested()); err == nil {
					t.Error("want the nested failure")
				}
				return d.Tx(ctx, func(ctx context.Context) error { return put(ctx, "after") }, db.Nested())
			})
			if err != nil {
				t.Fatal(err)
			}
			if k := keys(); k != "after,outer" {
				t.Fatalf("savepoint rollback kept the wrong rows: %q", k)
			}
		})
		t.Run("requires new survives outer rollback", func(t *testing.T) {
			reset()
			err := d.Tx(ctx, func(ctx context.Context) error {
				if err := d.Tx(ctx, func(ctx context.Context) error { return put(ctx, "audit") }, db.RequiresNew()); err != nil {
					return err
				}
				return errors.New("outer fails")
			})
			if err == nil || keys() != "audit" {
				t.Fatalf("%v %q", err, keys())
			}
		})
		t.Run("read only rejects writes", func(t *testing.T) {
			reset()
			err := d.Tx(ctx, func(ctx context.Context) error { return put(ctx, "ro") }, db.ReadOnly())
			if err == nil {
				t.Fatalf("a write in a read-only transaction must fail; rows: %q", keys())
			}
		})
		t.Run("after commit runs only on commit", func(t *testing.T) {
			reset()
			var ran atomic.Int32
			_ = d.Tx(ctx, func(ctx context.Context) error {
				db.AfterCommit(ctx, func(context.Context) { ran.Add(1) })
				return errors.New("no")
			})
			if ran.Load() != 0 {
				t.Fatal("hook ran after a rollback")
			}
			_ = d.Tx(ctx, func(ctx context.Context) error {
				db.AfterCommit(ctx, func(context.Context) { ran.Add(1) })
				return nil
			})
			if ran.Load() != 1 {
				t.Fatal("hook did not run after commit")
			}
		})
	})
}

func engineSuffix(e engine) string {
	if e.name == "mysql" {
		return "ENGINE=InnoDB"
	}
	return ""
}

// Two transactions that each read what the other writes: the database aborts
// one (Postgres 40001 / MySQL deadlock 1213) and db.Retry must make both succeed.
func TestRetryOnRealSerializationConflict(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, ctx := e.open(t, dsn, db.MigrationSet{}), context.Background()
		tbl := e.table(t, d, `CREATE TABLE {t} (id INT PRIMARY KEY, v INT NOT NULL) `+engineSuffix(e))
		ph := d.Dialect().Placeholder
		for i := 1; i <= 2; i++ {
			if _, err := d.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, v) VALUES (%d, 0)", tbl, i)); err != nil {
				t.Fatal(err)
			}
		}
		// Lock row 1 then row 2 in one tx, row 2 then row 1 in the other: a
		// deadlock on both engines. The barrier makes it deterministic on the
		// first attempt only; retries run unobstructed.
		var attempts atomic.Int32
		var barrier sync.WaitGroup
		barrier.Add(2)
		run := func(first, second int) error {
			var once sync.Once
			return d.Tx(ctx, func(ctx context.Context) error {
				attempts.Add(1)
				if _, err := d.Exec(ctx, "UPDATE "+tbl+" SET v = v + 1 WHERE id = "+ph(1), first); err != nil {
					return err
				}
				once.Do(func() { barrier.Done(); barrier.Wait() })
				_, err := d.Exec(ctx, "UPDATE "+tbl+" SET v = v + 1 WHERE id = "+ph(1), second)
				return err
			}, db.Retry(5))
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); errs[0] = run(1, 2) }()
		go func() { defer wg.Done(); errs[1] = run(2, 1) }()
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("both transactions must succeed after a retry: %v / %v", errs[0], errs[1])
		}
		if attempts.Load() < 3 {
			t.Fatalf("a deadlock must have forced at least one retry, attempts=%d", attempts.Load())
		}
		var a, b int
		_ = d.QueryRow(ctx, "SELECT v FROM "+tbl+" WHERE id = 1").Scan(&a)
		_ = d.QueryRow(ctx, "SELECT v FROM "+tbl+" WHERE id = 2").Scan(&b)
		if a != 2 || b != 2 {
			t.Fatalf("each row is incremented once per transaction: %d %d", a, b)
		}
	})
}

var baseMigs = map[string]string{
	"001_create_a.up.sql":   "CREATE TABLE {p}a (id BIGINT PRIMARY KEY, name VARCHAR(50));",
	"001_create_a.down.sql": "DROP TABLE {p}a;",
	"002_create_b.up.sql":   "CREATE TABLE {p}b (id BIGINT PRIMARY KEY); INSERT INTO {p}b (id) VALUES (1);",
	"002_create_b.down.sql": "DROP TABLE {p}b;",
}

func withPrefix(files map[string]string, p string) map[string]string {
	out := map[string]string{}
	for k, v := range files {
		out[k] = strings.ReplaceAll(v, "{p}", p)
	}
	return out
}

func TestMigrationsUpStatusDown(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		p := ""
		d, ctx := e.open(t, dsn, migFS(withPrefix(baseMigs, p))), context.Background()
		if count(t, d, p+"b") != 1 {
			t.Fatal("002 should have run its statements")
		}
		st, err := d.Migrator().Status(ctx)
		if err != nil || len(st) < 2 || !st[0].Applied || !st[1].Applied || st[1].Drift {
			t.Fatalf("%v %+v", err, st)
		}
		if again, err := d.Migrator().Up(ctx); err != nil || len(again) != 0 {
			t.Fatalf("Up is idempotent: %v %+v", err, again)
		}
		if rev, err := d.Migrator().Down(ctx, 1); err != nil || len(rev) != 1 || rev[0].Version != 2 {
			t.Fatalf("%v %+v", err, rev)
		}
		if _, err := d.Exec(ctx, "SELECT * FROM "+p+"b"); err == nil {
			t.Fatal("table b should be gone")
		}
		if up, _ := d.Migrator().Up(ctx); len(up) != 1 || count(t, d, p+"b") != 1 {
			t.Fatalf("re-applies the reverted one: %+v", up)
		}
	})
}

// A failing migration must not leave a half-applied schema on Postgres
// (transactional DDL). MySQL commits DDL implicitly, so it cannot offer that:
// this test records the real behaviour instead of assuming it.
func TestMigrationFailureRollback(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		p := ""
		files := map[string]string{
			"001_ok.up.sql":  "CREATE TABLE " + p + "ok (id INT);",
			"002_bad.up.sql": "CREATE TABLE " + p + "half (id INT); INSERT INTO " + p + "nope VALUES (1);",
		}
		admin := e.open(t, dsn, db.MigrationSet{})
		cfg := e.cfg(dsn)
		cfg.Migrate = "on"
		d, err := db.New(cfg, quiet, "test", migFS(files))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Stop(context.Background())
		if err := d.Start(context.Background()); err == nil {
			t.Fatal("a bad migration must fail startup")
		}
		ctx := context.Background()
		_, err = admin.Exec(ctx, "SELECT 1 FROM "+p+"half")
		half := err == nil
		_, err = admin.Exec(ctx, "SELECT 1 FROM "+p+"ok")
		okApplied := err == nil
		if !okApplied {
			t.Fatal("001 was committed before 002 failed and must remain")
		}
		switch e.name {
		case "postgres":
			if half {
				t.Fatal("postgres has transactional DDL: the failed migration must leave no table behind")
			}
		case "mysql":
			t.Logf("mysql: half-applied table present after a failed migration = %v (DDL is not transactional; documented limitation)", half)
		}
	})
}

// Several instances starting at once must apply each migration exactly once:
// Postgres uses an advisory lock, MySQL GET_LOCK.
func TestConcurrentMigrationStart(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		p := ""
		admin := e.open(t, dsn, db.MigrationSet{})
		set := migFS(withPrefix(baseMigs, p))
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				cfg := e.cfg(dsn)
				cfg.Migrate = "on"
				d, err := db.New(cfg, quiet, "test", set)
				if err != nil {
					errs <- err
					return
				}
				defer d.Stop(context.Background())
				errs <- d.Start(context.Background())
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("a concurrent starter failed instead of waiting for the lock: %v", err)
			}
		}
		if count(t, admin, p+"b") != 1 {
			t.Fatal("migration 002 inserted its row more than once or not at all")
		}
	})
}

func TestStartFailsWhenDatabaseUnreachable(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		bad := map[string]string{"postgres": "postgres://graft:graft@127.0.0.1:1/graft?sslmode=disable",
			"mysql": "root:graft@tcp(127.0.0.1:1)/graft"}[e.name]
		cfg := e.cfg(bad)
		cfg.PingTimeout = time.Second
		d, err := db.New(cfg, quiet, "test", db.MigrationSet{})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Start(context.Background()); err == nil {
			t.Fatal("an unreachable database must fail startup")
		}
	})
}
