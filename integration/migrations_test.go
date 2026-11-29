package integration

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
)

const lockKey = 0x67726166 // the migrator's advisory-lock key

func startErr(t testing.TB, e engine, dsn string, set db.MigrationSet, mod ...func(*db.Config)) (*db.DB, error) {
	t.Helper()
	cfg := e.cfg(dsn)
	for _, m := range mod {
		m(&cfg)
	}
	d, err := db.New(cfg, quiet, "test", set)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d, d.Start(context.Background())
}

func mode(m string) func(*db.Config) { return func(c *db.Config) { c.Migrate = m } }

// A migration that fails part-way: Postgres rolls it back whole (transactional
// DDL); MySQL cannot, so the migration is left marked dirty and everything
// after it is blocked until a person looks at the schema and resolves it.
func TestMigrationFailureLeavesDirtyOnlyWhereDDLIsNotTransactional(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		bad := map[string]string{
			"001_ok.up.sql":    "CREATE TABLE ok (id INT);",
			"002_bad.up.sql":   "CREATE TABLE half (id INT); INSERT INTO nope VALUES (1);",
			"003_later.up.sql": "CREATE TABLE later (id INT);",
		}
		d, err := startErr(t, e, dsn, migFS(bad), mode("on"))
		if err == nil {
			t.Fatal("a bad migration must fail startup")
		}
		st, _ := d.Migrator().Status(ctx)
		switch e.name {
		case "postgres":
			if st[1].Dirty || st[1].Applied {
				t.Fatalf("a transactional migration leaves no trace: %+v", st)
			}
			return
		}
		if !st[0].Applied || !st[1].Dirty || st[2].Applied {
			t.Fatalf("mysql: 002 must be dirty and 003 untouched: %+v", st)
		}
		if _, err := d.Migrator().Up(ctx); err == nil || !strings.Contains(err.Error(), "dirty") {
			t.Fatalf("Up must refuse while dirty: %v", err)
		}
		if _, err := startErr(t, e, dsn, migFS(bad), mode("check")); err == nil || !strings.Contains(err.Error(), "dirty") {
			t.Fatalf("a check must refuse a dirty database: %v", err)
		}
		// a person looks, undoes the half-applied change, and says "not applied"
		if _, err := d.Exec(ctx, "DROP TABLE half"); err != nil {
			t.Fatal(err)
		}
		if err := d.Migrator().Resolve(ctx, 2, false); err != nil {
			t.Fatal(err)
		}
		fixed := map[string]string{
			"001_ok.up.sql":    bad["001_ok.up.sql"],
			"002_bad.up.sql":   "CREATE TABLE half (id INT);",
			"003_later.up.sql": bad["003_later.up.sql"],
		}
		if _, err := startErr(t, e, dsn, migFS(fixed), mode("on")); err != nil {
			t.Fatalf("after resolving, the corrected migration runs: %v", err)
		}
	})
}

// CREATE INDEX CONCURRENTLY cannot run in a transaction block: the directive is
// how a Postgres migration says so.
func TestNoTransactionDirectivePostgres(t *testing.T) {
	dsn := need(t, "GRAFT_IT_PG_DSN")
	e := engines[0]
	dsn = e.isolated(t, dsn)
	files := func(directive string) db.MigrationSet {
		return migFS(map[string]string{
			"001_t.up.sql":   "CREATE TABLE t (id BIGINT, v INT);",
			"002_idx.up.sql": directive + "CREATE INDEX CONCURRENTLY t_v ON t (v);",
		})
	}
	if _, err := startErr(t, e, e.isolated(t, need(t, "GRAFT_IT_PG_DSN")), files(""), mode("on")); err == nil || !strings.Contains(err.Error(), "CONCURRENTLY") {
		t.Fatalf("inside a transaction the statement is refused: %v", err)
	}
	d, err := startErr(t, e, dsn, files("-- graft:no-transaction\n"), mode("on"))
	if err != nil {
		t.Fatalf("with the directive it runs: %v", err)
	}
	st, _ := d.Migrator().Status(context.Background())
	if !st[1].Applied || st[1].Dirty {
		t.Fatalf("%+v", st)
	}
}

// A holder that never lets go of the migration lock must not hang a deploy.
func TestMigrationLockTimeout(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		holder := e.open(t, dsn, db.MigrationSet{})
		conn, err := holder.Pool().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		locker, ok := holder.Dialect().(db.AdvisoryLocker)
		if !ok {
			t.Fatalf("%s has no advisory lock", holder.Dialect().Name())
		}
		release, err := locker.AdvisoryLock(ctx, conn, lockKey, 0)
		if err != nil {
			t.Fatal(err)
		}
		short := func(c *db.Config) { c.MigrateLockTimeout = time.Second; c.Migrate = "on" }
		began := time.Now()
		_, err = startErr(t, e, dsn, migFS(withPrefix(baseMigs, "")), short)
		if err == nil || !strings.Contains(err.Error(), "not acquired within") {
			t.Fatalf("want a lock timeout, got %v", err)
		}
		if took := time.Since(began); took > 10*time.Second {
			t.Fatalf("gave up after %v, not after about a second", took)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if _, err := startErr(t, e, dsn, migFS(withPrefix(baseMigs, "")), short); err != nil {
			t.Fatalf("once the lock is free the migration proceeds: %v", err)
		}
	})
}

func TestSchemaDriftOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		d, err := startErr(t, e, dsn, migFS(withPrefix(baseMigs, "")), mode("on"))
		if err != nil {
			t.Fatal(err)
		}
		rep, err := d.Migrator().Check(ctx)
		if err != nil || len(rep.Problems) != 0 || rep.Pending != 0 {
			t.Fatalf("a freshly migrated database is clean: %v %+v", err, rep)
		}
		// outside changes: a new column on a managed table (drift), a table nobody
		// migrates (ignored), an index on a managed table (a new object: ignored)
		for _, q := range []string{"ALTER TABLE a ADD COLUMN sneaky INT", "CREATE TABLE other_tool (id INT)", "CREATE INDEX a_name ON a (name)"} {
			if _, err := d.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		rep, _ = d.Migrator().Check(ctx)
		if len(rep.SchemaDrift) != 1 || rep.SchemaDrift[0].Object != "table:a" || !rep.Failed(false) {
			t.Fatalf("%+v", rep.SchemaDrift)
		}
		if _, err := startErr(t, e, dsn, migFS(withPrefix(baseMigs, "")), mode("check")); err == nil || !strings.Contains(err.Error(), "table:a") {
			t.Fatalf("check mode refuses a drifted schema: %v", err)
		}
		if _, err := d.Exec(ctx, "ALTER TABLE a DROP COLUMN sneaky"); err != nil {
			t.Fatal(err)
		}
		if rep, _ = d.Migrator().Check(ctx); len(rep.SchemaDrift) != 0 {
			t.Fatalf("undoing the manual change clears the drift: %+v", rep.SchemaDrift)
		}
		if _, err := d.Exec(ctx, "DROP TABLE b"); err != nil {
			t.Fatal(err)
		}
		rep, _ = d.Migrator().Check(ctx)
		var tableGone bool // the table's own primary key goes with it and is listed too
		for _, diff := range rep.SchemaDrift {
			tableGone = tableGone || (diff.Object == "table:b" && diff.Change == "dropped")
			if diff.Change != "dropped" {
				t.Fatalf("%+v", rep.SchemaDrift)
			}
		}
		if !tableGone {
			t.Fatalf("%+v", rep.SchemaDrift)
		}
		if err := d.Migrator().AcceptSchema(ctx); err != nil {
			t.Fatal(err)
		}
		if rep, _ = d.Migrator().Check(ctx); len(rep.SchemaDrift) != 0 {
			t.Fatalf("accepted: %+v", rep.SchemaDrift)
		}
	})
}

func TestCheckModeStartup(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		set := migFS(withPrefix(baseMigs, ""))
		if _, err := startErr(t, e, dsn, set, mode("check")); err == nil || !strings.Contains(err.Error(), "pending") {
			t.Fatalf("an unmigrated database fails a check: %v", err)
		}
		admin := e.open(t, dsn, db.MigrationSet{})
		if _, err := admin.Exec(context.Background(), "SELECT 1 FROM graft_migrations"); err == nil {
			t.Fatal("a check must not create the history table")
		}
		if _, err := startErr(t, e, dsn, set, mode("on")); err != nil {
			t.Fatal(err)
		}
		if _, err := startErr(t, e, dsn, set, mode("check")); err != nil {
			t.Fatalf("a migrated database passes: %v", err)
		}
		edited := withPrefix(baseMigs, "")
		edited["001_create_a.up.sql"] += " -- edited"
		if _, err := startErr(t, e, dsn, migFS(edited), mode("check")); err == nil || !strings.Contains(err.Error(), "edited after it was applied") {
			t.Fatalf("%v", err)
		}
	})
}

// A history table written by the first release has no down_checksum, dirty or
// schema_snapshot columns: it must be read as is by a check, and upgraded by Up.
func TestHistoryTableWrittenByAnEarlierVersion(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		set := migFS(withPrefix(baseMigs, ""))
		d, err := startErr(t, e, dsn, set, mode("off"))
		if err != nil {
			t.Fatal(err)
		}
		p := d.Dialect().Placeholder
		for _, q := range []string{
			"CREATE TABLE graft_migrations (version BIGINT PRIMARY KEY, name VARCHAR(255) NOT NULL, checksum VARCHAR(64) NOT NULL, applied_at TIMESTAMP NOT NULL)",
			"CREATE TABLE a (id BIGINT PRIMARY KEY, name VARCHAR(50))",
			"CREATE TABLE b (id BIGINT PRIMARY KEY)",
		} {
			if _, err := d.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		for _, mg := range d.Migrator().Migrations() {
			if _, err := d.Exec(ctx, "INSERT INTO graft_migrations (version, name, checksum, applied_at) VALUES ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+")",
				mg.Version, mg.Name, mg.Checksum, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}
		rep, err := d.Migrator().Check(ctx)
		if err != nil || rep.Pending != 0 || len(rep.Problems) != 0 || rep.Note != "" {
			t.Fatalf("a legacy table is readable: %v %+v", err, rep)
		}
		if _, err := startErr(t, e, dsn, set, mode("check")); err != nil {
			t.Fatalf("check mode passes against a legacy history: %v", err)
		}
		if _, err := d.Migrator().Up(ctx); err != nil {
			t.Fatal(err)
		}
		var down string
		if err := d.QueryRow(ctx, "SELECT down_checksum FROM graft_migrations WHERE version = 1").Scan(&down); err != nil || down == "" {
			t.Fatalf("columns added and down checksum backfilled: %q %v", down, err)
		}
	})
}

func TestMySQLMultiStatementHint(t *testing.T) {
	e := engines[1]
	dsn := strings.Replace(need(t, e.env), "&multiStatements=true", "", 1)
	dsn = e.isolated(t, dsn)
	_, err := startErr(t, e, dsn, migFS(withPrefix(baseMigs, "")), mode("on"))
	if err == nil || !strings.Contains(err.Error(), "multiStatements=true") {
		t.Fatalf("a missing multiStatements flag should be named: %v", err)
	}
}

func TestMigrateToolOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		d, err := startErr(t, e, dsn, migFS(withPrefix(baseMigs, "")), mode("off"))
		if err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (string, error) {
			var out bytes.Buffer
			_, err := d.RunTool(context.Background(), "migrate", args, &out)
			return out.String(), err
		}
		if _, err := run("check"); err == nil {
			t.Fatal("pending migrations fail a check")
		}
		if out, err := run("up"); err != nil || !strings.Contains(out, "2 migration(s) applied") {
			t.Fatalf("%v\n%s", err, out)
		}
		if out, err := run("check"); err != nil || !strings.Contains(out, "ok:") {
			t.Fatalf("%v\n%s", err, out)
		}
		if out, err := run("down", "--to", "1"); err != nil || !strings.Contains(out, "1 migration(s) reverted") {
			t.Fatalf("%v\n%s", err, out)
		}
		if out, err := run("status"); err != nil || !strings.Contains(out, "pending") {
			t.Fatalf("%v\n%s", err, out)
		}
	})
}
