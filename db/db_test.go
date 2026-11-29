package db

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"github.com/Octophyn/graft/tracetest"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"

	_ "modernc.org/sqlite"
)

var (
	quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
	dbSeq atomic.Int64
)

// newDB opens a private in-memory SQLite database and starts it.
func newDB(t *testing.T, migs MigrationSet) *DB {
	t.Helper()
	cfg := Config{Driver: "sqlite", DSN: fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1)),
		MaxOpenConns: 4, MaxIdleConns: 4, PingTimeout: time.Second, Migrate: "on", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour}
	d, err := New(cfg, quiet, "test", migs)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d
}

func exec(t *testing.T, d *DB, q string, args ...any) {
	t.Helper()
	if _, err := d.Exec(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, d *DB, table string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func kv(t *testing.T) *DB {
	d := newDB(t, MigrationSet{})
	exec(t, d, "CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)")
	return d
}

func put(ctx context.Context, d *DB, k string) error {
	_, err := d.Exec(ctx, "INSERT INTO kv (k, v) VALUES (?, 'x')", k)
	return err
}

// ---- transactions

func TestTxCommitRollbackPanic(t *testing.T) {
	d, ctx := kv(t), context.Background()
	if err := d.Tx(ctx, func(ctx context.Context) error { return put(ctx, d, "a") }); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	if err := d.Tx(ctx, func(ctx context.Context) error {
		if err := put(ctx, d, "b"); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic must propagate")
			}
		}()
		_ = d.Tx(ctx, func(ctx context.Context) error {
			_ = put(ctx, d, "c")
			panic("kaboom")
		})
	}()
	if n := count(t, d, "kv"); n != 1 {
		t.Fatalf("only 'a' should be committed, got %d rows", n)
	}
	// the pool is healthy after a panic: no leaked transaction holding a connection
	if err := d.Tx(ctx, func(ctx context.Context) error { return put(ctx, d, "d") }); err != nil {
		t.Fatal(err)
	}
}

func TestTxJoinsAndRollbackOnly(t *testing.T) {
	d, ctx := kv(t), context.Background()
	err := d.Tx(ctx, func(ctx context.Context) error {
		if !InTx(ctx) {
			t.Error("ctx must carry the tx")
		}
		_ = put(ctx, d, "a")
		return d.Tx(ctx, func(ctx context.Context) error { return put(ctx, d, "b") }) // joins
	})
	if err != nil || count(t, d, "kv") != 2 {
		t.Fatalf("%v %d", err, count(t, d, "kv"))
	}
	// inner joined call fails, outer swallows the error: must not commit half the work
	err = d.Tx(ctx, func(ctx context.Context) error {
		_ = put(ctx, d, "c")
		_ = d.Tx(ctx, func(ctx context.Context) error { return errors.New("inner failed") })
		return nil
	})
	if !errors.Is(err, ErrRollbackOnly) || count(t, d, "kv") != 2 {
		t.Fatalf("want ErrRollbackOnly and no new rows, got %v / %d", err, count(t, d, "kv"))
	}
}

func TestNestedSavepoint(t *testing.T) {
	d, ctx := kv(t), context.Background()
	err := d.Tx(ctx, func(ctx context.Context) error {
		_ = put(ctx, d, "outer")
		// A duplicate key inside a savepoint is recoverable.
		if err := d.Tx(ctx, func(ctx context.Context) error {
			_ = put(ctx, d, "inner")
			return put(ctx, d, "outer") // violates the primary key
		}, Nested()); err == nil {
			t.Error("want the nested failure")
		}
		return d.Tx(ctx, func(ctx context.Context) error { return put(ctx, d, "after") }, Nested())
	})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	rows, _ := d.Query(ctx, "SELECT k FROM kv ORDER BY k")
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	if strings.Join(keys, ",") != "after,outer" {
		t.Fatalf("savepoint rollback kept the wrong rows: %v", keys)
	}
}

func TestRequiresNewIsIndependent(t *testing.T) {
	d, ctx := kv(t), context.Background()
	err := d.Tx(ctx, func(ctx context.Context) error {
		if err := d.Tx(ctx, func(ctx context.Context) error { return put(ctx, d, "audit") }, RequiresNew()); err != nil {
			return err
		}
		return errors.New("outer fails")
	})
	if err == nil || count(t, d, "kv") != 1 {
		t.Fatalf("inner RequiresNew commit must survive the outer rollback: %v %d", err, count(t, d, "kv"))
	}
}

func TestAfterCommit(t *testing.T) {
	d, ctx := kv(t), context.Background()
	var ran []string
	_ = d.Tx(ctx, func(ctx context.Context) error {
		AfterCommit(ctx, func(ctx context.Context) {
			if InTx(ctx) {
				t.Error("hooks run after the transaction ended")
			}
			ran = append(ran, "committed")
		})
		if len(ran) != 0 {
			t.Error("must not run before commit")
		}
		return nil
	})
	_ = d.Tx(ctx, func(ctx context.Context) error {
		AfterCommit(ctx, func(context.Context) { ran = append(ran, "rolled back!") })
		return errors.New("fail")
	})
	AfterCommit(ctx, func(context.Context) { ran = append(ran, "immediate") }) // no tx: runs now
	_ = d.Tx(ctx, func(ctx context.Context) error {
		AfterCommit(ctx, func(context.Context) { panic("hook bug") })
		return nil
	}) // a panicking hook must not fail a committed transaction
	if strings.Join(ran, ",") != "committed,immediate" {
		t.Fatalf("%v", ran)
	}
}

type retryDialect struct{ sqlite }

func (retryDialect) IsRetryable(err error) bool { return strings.Contains(err.Error(), "conflict") }

func TestRetryOnTransientConflict(t *testing.T) {
	d, ctx := kv(t), context.Background()
	d.dialect = retryDialect{}
	attempts := 0
	err := d.Tx(ctx, func(ctx context.Context) error {
		attempts++
		if err := put(ctx, d, fmt.Sprint("k", attempts)); err != nil {
			return err
		}
		if attempts < 3 {
			return errors.New("serialization conflict")
		}
		return nil
	}, Retry(3))
	if err != nil || attempts != 3 {
		t.Fatalf("%v after %d attempts", err, attempts)
	}
	if n := count(t, d, "kv"); n != 1 {
		t.Fatalf("each failed attempt must roll back; got %d rows", n)
	}
	// non-retryable errors are not retried; retries are bounded
	attempts = 0
	if err := d.Tx(ctx, func(context.Context) error { attempts++; return errors.New("permanent") }, Retry(3)); err == nil || attempts != 1 {
		t.Fatalf("%v %d", err, attempts)
	}
	attempts = 0
	_ = d.Tx(ctx, func(context.Context) error { attempts++; return errors.New("conflict forever") }, Retry(2))
	if attempts != 3 {
		t.Fatalf("1 try + 2 retries, got %d", attempts)
	}
}

func TestGenericTxReturnsValue(t *testing.T) {
	d, ctx := kv(t), context.Background()
	n, err := Tx(ctx, d, func(ctx context.Context) (int, error) { return 42, put(ctx, d, "a") })
	if err != nil || n != 42 {
		t.Fatalf("%v %d", err, n)
	}
	n, err = Tx(ctx, d, func(context.Context) (int, error) { return 7, errors.New("no") })
	if err == nil || n != 0 {
		t.Fatalf("a failed Tx returns the zero value: %v %d", err, n)
	}
}

func TestReadOnlyTx(t *testing.T) {
	d, ctx := kv(t), context.Background()
	if err := d.Tx(ctx, func(ctx context.Context) error { _, err := d.Query(ctx, "SELECT 1"); return err }, ReadOnly()); err != nil {
		t.Fatal(err)
	}
}

// ---- mapping

type kvRow struct {
	K string
	V string
}

func TestQueryAllAndOne(t *testing.T) {
	d, ctx := kv(t), context.Background()
	exec(t, d, "INSERT INTO kv VALUES ('a','1'), ('b','2')")
	rows, err := QueryAll[kvRow](ctx, d, "SELECT k, v FROM kv ORDER BY k")
	if err != nil || len(rows) != 2 || rows[1] != (kvRow{"b", "2"}) {
		t.Fatalf("%v %+v", err, rows)
	}
	one, err := QueryOne[kvRow](ctx, d, "SELECT k, v FROM kv WHERE k = ?", "a")
	if err != nil || one.V != "1" {
		t.Fatalf("%v %+v", err, one)
	}
	if _, err := QueryOne[kvRow](ctx, d, "SELECT k, v FROM kv WHERE k = ?", "zzz"); !errors.Is(err, ErrNotFound) || !IsNotFound(err) {
		t.Fatalf("%v", err)
	}
	if _, err := QueryAll[kvRow](ctx, d, "SELECT k AS nope FROM kv"); err == nil || !strings.Contains(err.Error(), `column "nope" has no field`) {
		t.Fatalf("unknown columns must be an error, got %v", err)
	}
	if ErrNotFound.HTTPStatus != 404 {
		t.Fatal("ErrNotFound must map to 404")
	}
}

func TestSnake(t *testing.T) {
	for in, want := range map[string]string{"ID": "id", "UserID": "user_id", "CreatedAt": "created_at", "HTTPCode": "http_code", "Name": "name"} {
		if got := snake(in); got != want {
			t.Errorf("%s: %s != %s", in, got, want)
		}
	}
}

// ---- repository

type Note struct {
	ID        int64
	Title     string
	Body      *string // nullable
	CreatedAt time.Time
}

func noteRepo(t *testing.T) (*Repository[Note, int64], *DB) {
	d := newDB(t, MigrationSet{})
	exec(t, d, `CREATE TABLE notes (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, body TEXT, created_at TIMESTAMP NOT NULL)`)
	r, err := NewRepository[Note, int64](d, "notes")
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func TestRepositoryCRUD(t *testing.T) {
	r, d := noteRepo(t)
	ctx := context.Background()
	body := "hello"
	n := Note{Title: "first", Body: &body, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	if err := r.Insert(ctx, &n); err != nil || n.ID != 1 {
		t.Fatalf("insert must fill the generated id: %v %+v", err, n)
	}
	n2 := Note{Title: "second", CreatedAt: n.CreatedAt}
	if err := r.Save(ctx, &n2); err != nil || n2.ID != 2 { // zero id -> insert
		t.Fatalf("%v %+v", err, n2)
	}
	got, err := r.FindByID(ctx, 1)
	if err != nil || got.Title != "first" || got.Body == nil || *got.Body != "hello" || !got.CreatedAt.Equal(n.CreatedAt) {
		t.Fatalf("%v %+v", err, got)
	}
	if got2, _ := r.FindByID(ctx, 2); got2.Body != nil {
		t.Fatal("NULL must map to a nil pointer")
	}
	n.Title = "renamed"
	if err := r.Save(ctx, &n); err != nil { // non-zero id -> update
		t.Fatal(err)
	}
	if got, _ = r.FindByID(ctx, 1); got.Title != "renamed" {
		t.Fatalf("%+v", got)
	}
	if err := r.Update(ctx, Note{ID: 99, Title: "x", CreatedAt: n.CreatedAt}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("updating a missing row: %v", err)
	}
	if c, _ := r.Count(ctx); c != 2 {
		t.Fatalf("count %d", c)
	}
	if ok, _ := r.Exists(ctx, 2); !ok {
		t.Fatal("exists")
	}
	if ok, _ := r.Exists(ctx, 3); ok {
		t.Fatal("must not exist")
	}
	page, _ := r.Find(ctx, Page{Limit: 1, Offset: 1})
	if len(page) != 1 || page[0].ID != 2 {
		t.Fatalf("%+v", page)
	}
	if err := r.Delete(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := r.FindByID(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	_ = d
}

func TestRepositoryJoinsTransactions(t *testing.T) {
	r, d := noteRepo(t)
	ctx := context.Background()
	_ = d.Tx(ctx, func(ctx context.Context) error {
		n := Note{Title: "ghost", CreatedAt: time.Now()}
		_ = r.Insert(ctx, &n)
		return errors.New("rollback")
	})
	if c, _ := r.Count(ctx); c != 0 {
		t.Fatalf("repository writes must join the context transaction, found %d rows", c)
	}
}

type Tag struct {
	Code string
	Name string
}

type NoID struct{ Name string }
type WrongID struct{ ID string }

func TestRepositoryMappingErrorsAndManualID(t *testing.T) {
	d := newDB(t, MigrationSet{})
	if _, err := NewRepository[NoID, int](d, "x"); err == nil || !strings.Contains(err.Error(), "needs an ID field") {
		t.Fatalf("%v", err)
	}
	if _, err := NewRepository[WrongID, int](d, "x"); err == nil || !strings.Contains(err.Error(), "ID type") {
		t.Fatalf("%v", err)
	}
	type Doc struct {
		ID   string
		Text string
	}
	exec(t, d, "CREATE TABLE docs (id TEXT PRIMARY KEY, text TEXT)")
	r, err := NewRepository[Doc, string](d, "docs", ManualID())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := r.Insert(ctx, &Doc{ID: "abc", Text: "t"}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.FindByID(ctx, "abc"); err != nil || got.Text != "t" {
		t.Fatalf("%v %+v", err, got)
	}
}

// ---- migrations

func migFS(files map[string]string) MigrationSet {
	m := fstest.MapFS{}
	for n, c := range files {
		m["migrations/"+n] = &fstest.MapFile{Data: []byte(c)}
	}
	return MigrationSet{FS: m, Dir: "migrations"}
}

var baseMigs = map[string]string{
	"001_create_a.up.sql":   "CREATE TABLE a (id INTEGER PRIMARY KEY, name TEXT);",
	"001_create_a.down.sql": "DROP TABLE a;",
	"002_create_b.up.sql":   "CREATE TABLE b (id INTEGER PRIMARY KEY); INSERT INTO b (id) VALUES (1);",
	"002_create_b.down.sql": "DROP TABLE b;",
}

func TestMigrationsUpStatusDown(t *testing.T) {
	d := newDB(t, migFS(baseMigs)) // Start applied them
	ctx := context.Background()
	if count(t, d, "b") != 1 {
		t.Fatal("002 should have run its statements")
	}
	st, err := d.Migrator().Status(ctx)
	if err != nil || len(st) != 2 || !st[0].Applied || !st[1].Applied || st[1].Drift || st[0].AppliedAt.IsZero() {
		t.Fatalf("%v %+v", err, st)
	}
	again, err := d.Migrator().Up(ctx)
	if err != nil || len(again) != 0 {
		t.Fatalf("Up is idempotent: %v %+v", err, again)
	}
	rev, err := d.Migrator().Down(ctx, 1)
	if err != nil || len(rev) != 1 || rev[0].Version != 2 {
		t.Fatalf("%v %+v", err, rev)
	}
	if _, err := d.Exec(ctx, "SELECT * FROM b"); err == nil {
		t.Fatal("table b should be gone")
	}
	st, _ = d.Migrator().Status(ctx)
	if !st[0].Applied || st[1].Applied {
		t.Fatalf("%+v", st)
	}
	up, _ := d.Migrator().Up(ctx)
	if len(up) != 1 || count(t, d, "b") != 1 {
		t.Fatalf("re-applies the reverted one: %+v", up)
	}
}

func TestMigrationFailureRollsBackThatMigration(t *testing.T) {
	files := map[string]string{
		"001_ok.up.sql":  "CREATE TABLE ok (id INTEGER);",
		"002_bad.up.sql": "CREATE TABLE half (id INTEGER); INSERT INTO nope VALUES (1);",
	}
	cfg := Config{Driver: "sqlite", DSN: fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1)), MaxOpenConns: 4,
		MaxIdleConns: 4, PingTimeout: time.Second, Migrate: "on", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour}
	d, err := New(cfg, quiet, "test", migFS(files))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop(context.Background())
	err = d.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "2_bad failed") {
		t.Fatalf("got %v", err)
	}
	ctx := context.Background()
	if _, e := d.Exec(ctx, "SELECT * FROM half"); e == nil {
		t.Fatal("the failed migration must be rolled back entirely")
	}
	st, _ := d.Migrator().Status(ctx)
	if !st[0].Applied || st[1].Applied {
		t.Fatalf("001 stays applied, 002 does not: %+v", st)
	}
}

func TestMigrationSafetyChecks(t *testing.T) {
	run := func(t *testing.T, d *DB, files map[string]string) error {
		m, err := newMigrator(d, migFS(files))
		if err != nil {
			return err
		}
		_, err = m.Up(context.Background())
		return err
	}
	t.Run("edited after apply", func(t *testing.T) {
		d := newDB(t, migFS(baseMigs))
		edited := map[string]string{"001_create_a.up.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY, name TEXT, extra TEXT);",
			"002_create_b.up.sql": baseMigs["002_create_b.up.sql"]}
		if err := run(t, d, edited); err == nil || !strings.Contains(err.Error(), "edited after it was applied") {
			t.Fatalf("%v", err)
		}
		m, _ := newMigrator(d, migFS(edited))
		st, _ := m.Status(context.Background())
		if !st[0].Drift {
			t.Fatalf("Status must flag drift: %+v", st)
		}
	})
	t.Run("applied file deleted", func(t *testing.T) {
		d := newDB(t, migFS(baseMigs))
		if err := run(t, d, map[string]string{"001_create_a.up.sql": baseMigs["001_create_a.up.sql"]}); err == nil ||
			!strings.Contains(err.Error(), "file is missing") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("out of order", func(t *testing.T) {
		d := newDB(t, migFS(baseMigs))
		files := map[string]string{}
		for k, v := range baseMigs {
			files[k] = v
		}
		// versions 1 and 2 are applied; a new version 0 appears
		files["000_late.up.sql"] = "CREATE TABLE late (id INTEGER);"
		if err := run(t, d, files); err == nil || !strings.Contains(err.Error(), "older than the latest applied") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("bad file names", func(t *testing.T) {
		d := newDB(t, MigrationSet{})
		if _, err := newMigrator(d, migFS(map[string]string{"create_a.sql": "x"})); err == nil {
			t.Fatal("unnamed version must be rejected")
		}
		if _, err := newMigrator(d, migFS(map[string]string{"001_a.down.sql": "x"})); err == nil ||
			!strings.Contains(err.Error(), "no .up.sql") {
			t.Fatalf("%v", err)
		}
	})
}

// ---- lifecycle, config and the module

func TestStartFailsWhenDatabaseUnreachable(t *testing.T) {
	cfg := Config{Driver: "sqlite", DSN: "file:/nonexistent-dir/x.db", MaxOpenConns: 1, MaxIdleConns: 1,
		PingTimeout: time.Second, Migrate: "off"}
	d, err := New(cfg, quiet, "test", MigrationSet{})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Stop(context.Background())
	if err := d.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot reach") {
		t.Fatalf("got %v", err)
	}
}

func TestUnknownDriverAndDialect(t *testing.T) {
	if _, err := New(Config{Driver: "oracle9", DSN: "x", MaxOpenConns: 1}, quiet, "test", MigrationSet{}); err == nil ||
		!strings.Contains(err.Error(), "no dialect") {
		t.Fatalf("%v", err)
	}
	RegisterDialect("ghost", sqlite{}) // dialect known, driver never imported
	if _, err := New(Config{Driver: "ghost", DSN: "x", MaxOpenConns: 1}, quiet, "test", MigrationSet{}); err == nil ||
		!strings.Contains(err.Error(), "is the driver imported") {
		t.Fatalf("%v", err)
	}
}

func TestDialects(t *testing.T) {
	pg, _ := dialectFor("pgx")
	if _, locks := pg.(AdvisoryLocker); pg.Placeholder(3) != "$3" || pg.Quote(`a.b"c`) != `"a"."b""c"` || !locks {
		t.Fatal("postgres dialect")
	}
	lite, _ := dialectFor("sqlite")
	if _, locks := lite.(AdvisoryLocker); locks {
		t.Fatal("sqlite has no cluster-wide lock")
	}
	for name, want := range map[string]bool{"pgx": true, "mysql": true, "sqlite": true} {
		d, _ := dialectFor(name)
		if _, ok := d.(SchemaIntrospector); ok != want {
			t.Errorf("%s: SchemaIntrospector %v", name, ok)
		}
	}
	if my, _ := dialectFor("mysql"); my.(TransactionalDDL).TransactionalDDL() {
		t.Fatal("mysql DDL is not transactional")
	}
	my, _ := dialectFor("mysql")
	if my.Placeholder(2) != "?" || my.Quote("t") != "`t`" || my.SupportsReturning() {
		t.Fatal("mysql dialect")
	}
	if !pg.IsRetryable(sqlStateErr("40001")) || !pg.IsRetryable(fmt.Errorf("wrapped: %w", sqlStateErr("40P01"))) || pg.IsRetryable(sqlStateErr("23505")) {
		t.Fatal("postgres retryable codes: serialization_failure and deadlock only")
	}
}

type sqlStateErr string

func (e sqlStateErr) Error() string    { return "pg error " + string(e) }
func (e sqlStateErr) SQLState() string { return string(e) }

// A dialect with an advisory lock holds one connection during migrations, so a
// one-connection pool would deadlock: that is rejected up front.
func TestMigrationLockNeedsTwoConnections(t *testing.T) {
	aliasOnce.Do(func() {
		pool, _ := stdsql.Open("sqlite", "file:alias?mode=memory")
		stdsql.Register("sqlite-locking", pool.Driver())
		RegisterDialect("sqlite-locking", lockingSQLite{})
	})
	one := Config{Driver: "sqlite", DSN: "file:x?mode=memory", MaxOpenConns: 1, Migrate: "on"}
	if _, err := New(one, quiet, "test", migFS(baseMigs)); err != nil {
		t.Fatalf("a dialect without a lock is fine with one connection: %v", err)
	}
	one.Driver = "sqlite-locking"
	if _, err := New(one, quiet, "test", migFS(baseMigs)); err == nil || !strings.Contains(err.Error(), "at least 2") {
		t.Fatalf("got %v", err)
	}
	one.Migrate = "off"
	if _, err := New(one, quiet, "test", migFS(baseMigs)); err != nil {
		t.Fatalf("no migrations run, so no lock connection is needed: %v", err)
	}
}

var aliasOnce sync.Once

type lockingSQLite struct{ sqlite }

func (lockingSQLite) AdvisoryLock(context.Context, Conn, int64, time.Duration) (func() error, error) {
	return func() error { return nil }, nil
}

// coreOnly is a dialect written against the core method set alone: it must
// work (migrations without a lock, no drift detection) and keep compiling as
// capabilities are added.
type coreOnly struct{}

func (coreOnly) Name() string            { return "coreonly" }
func (coreOnly) Placeholder(int) string  { return "?" }
func (coreOnly) Quote(s string) string   { return `"` + s + `"` }
func (coreOnly) SupportsReturning() bool { return false }
func (coreOnly) IsRetryable(error) bool  { return false }

var coreOnce sync.Once

func TestDialectWithOnlyTheCoreMethods(t *testing.T) {
	coreOnce.Do(func() {
		pool, _ := stdsql.Open("sqlite", "file:core?mode=memory")
		stdsql.Register("sqlite-core", pool.Driver())
		RegisterDialect("sqlite-core", coreOnly{})
	})
	d, err := New(Config{Driver: "sqlite-core", DSN: "file:coreonly?mode=memory&cache=shared", MaxOpenConns: 1, MaxIdleConns: 1, PingTimeout: time.Second, Migrate: "on", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour}, quiet, "test", migFS(baseMigs))
	if err != nil {
		t.Fatalf("a core-only dialect migrates without a lock, on one connection: %v", err)
	}
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	if d.Dialect().Name() != "coreonly" {
		t.Fatal(d.Dialect().Name())
	}
}

func TestRegisterDialectRejectsNil(t *testing.T) {
	for _, f := range []func(){
		func() { RegisterDialect("", coreOnly{}) },
		func() { RegisterDialect("x", nil) },
		func() { WithDialect("x", nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("expected a panic")
				}
			}()
			f()
		}()
	}
}

type userRow struct {
	ID   int64
	Name string
}

func TestModuleEndToEnd(t *testing.T) {
	cfg := config.FromMap(map[string]any{"database": map[string]any{
		"driver": "sqlite", "dsn": fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1)), "max_open_conns": 4, "max_idle_conns": 4}})
	var d *DB
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), graft.Profile("dev"),
		Module(WithMigrations(migFS(map[string]string{
			"001_users.up.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL);"}).FS, "migrations")),
		graft.NewModule("t", graft.Invoke(func(db *DB) { d = db })))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil { // "auto" migrates in dev
		t.Fatal(err)
	}
	repo, err := NewRepository[userRow, int64](d, "users")
	if err != nil {
		t.Fatal(err)
	}
	u := userRow{Name: "ada"}
	if err := repo.Insert(context.Background(), &u); err != nil || u.ID != 1 {
		t.Fatalf("%v %+v", err, u)
	}
	if err := app.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := d.Ping(context.Background()); err == nil {
		t.Fatal("pool must be closed on Stop")
	}
}

func TestModuleMigrateAutoIsOffInProd(t *testing.T) {
	cfg := config.FromMap(map[string]any{"database": map[string]any{
		"driver": "sqlite", "dsn": fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1))}})
	var d *DB
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), graft.Profile("prod"),
		Module(WithMigrations(migFS(baseMigs).FS, "migrations")),
		graft.NewModule("t", graft.Invoke(func(db *DB) { d = db })))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())
	if _, err := d.Exec(context.Background(), "SELECT * FROM a"); err == nil {
		t.Fatal("prod must not auto-migrate")
	}
}

func TestInvalidConfigFailsStartup(t *testing.T) {
	cfg := config.FromMap(map[string]any{"database": map[string]any{"max_open_conns": 0}})
	_, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), Module())
	if err == nil || !strings.Contains(err.Error(), "database.driver: is required") ||
		!strings.Contains(err.Error(), "database.dsn: is required") || !strings.Contains(err.Error(), "database.max_open_conns") {
		t.Fatalf("every problem should be reported: %v", err)
	}
	if strings.Contains(fmt.Sprint(err), "secret") {
		t.Fatal("never print secrets")
	}
}

// ---- tracing

func TestStatementsAndTransactionsAreTraced(t *testing.T) {
	rec := tracetest.Install(t)
	d, ctx := kv(t), context.Background()
	rec2 := rec // spans from kv() setup are not interesting: look only at what follows
	before := len(rec2.Spans())
	err := d.Tx(ctx, func(ctx context.Context) error {
		if err := put(ctx, d, "a"); err != nil {
			return err
		}
		var n int
		return d.QueryRow(ctx, "SELECT COUNT(*) FROM kv WHERE k = ?", "a").Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	spans := rec.Spans()[before:]
	var tx, ins, sel *tracetest.Span
	for i := range spans {
		switch spans[i].Name {
		case "db.transaction":
			tx = &spans[i]
		case "INSERT":
			ins = &spans[i]
		case "SELECT":
			sel = &spans[i]
		}
	}
	if tx == nil || ins == nil || sel == nil {
		t.Fatalf("expected a transaction span and a span per statement: %+v", spans)
	}
	if ins.ParentID != tx.SpanID || sel.ParentID != tx.SpanID || ins.TraceID != tx.TraceID {
		t.Fatalf("statements inside Tx are children of the transaction span: %+v", spans)
	}
	if ins.Attrs["db.system"] != "sqlite" || !strings.Contains(ins.Attrs["db.query.text"].(string), "INSERT INTO kv") || ins.Kind != graft.SpanClient {
		t.Fatalf("%+v", ins)
	}
	if strings.Contains(fmt.Sprint(ins.Attrs), "'x'") && strings.Contains(fmt.Sprint(sel.Attrs), "\"a\"") {
		t.Fatal("argument values must never appear in spans")
	}

	// a failing statement marks its span, and a rolled-back transaction marks the transaction span
	boom := errors.New("fail")
	_ = d.Tx(ctx, func(ctx context.Context) error {
		_ = put(ctx, d, "a") // duplicate key
		return boom
	})
	var failed int
	for _, s := range rec.Spans() {
		if s.Err != nil {
			failed++
		}
	}
	if failed < 2 {
		t.Fatalf("both the failing INSERT and the rolled-back transaction must be marked failed, got %d failed spans", failed)
	}
}

func TestOperationParsing(t *testing.T) {
	for in, want := range map[string]string{"select 1": "SELECT", "  INSERT INTO t": "INSERT", "update\nt set": "UPDATE", "WITH x AS (select 1) select": "WITH", "": "SQL", "COMMIT": "COMMIT"} {
		if got := operation(in); got != want {
			t.Errorf("%q: %q != %q", in, got, want)
		}
	}
}

func TestUntracedStatementsDoNotAllocateForTracing(t *testing.T) {
	graft.SetTracer(nil)
	d := &DB{}
	ctx := context.Background()
	if n := testing.AllocsPerRun(100, func() { _, s := d.span(ctx, "SELECT 1"); s.End(nil) }); n > 0 {
		t.Fatalf("with tracing off a statement must pay nothing for it: %v allocs", n)
	}
}
