package db

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// newDBMode opens a private in-memory SQLite with the given migrate mode and profile.
func newDBMode(t *testing.T, migs MigrationSet, mode, profile string) (*DB, error) {
	t.Helper()
	cfg := Config{Driver: "sqlite", DSN: fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1)),
		MaxOpenConns: 4, MaxIdleConns: 4, PingTimeout: time.Second, Migrate: mode, ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour}
	d, err := New(cfg, quiet, profile, migs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	return d, d.Start(context.Background())
}

func with(files map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range files {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func TestUpToDownToPending(t *testing.T) {
	files := with(baseMigs, "003_c.up.sql", "CREATE TABLE c (id INTEGER);", "003_c.down.sql", "DROP TABLE c;")
	d, err := newDBMode(t, migFS(files), "off", "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, m := context.Background(), d.Migrator()
	if p, _ := m.Pending(ctx); len(p) != 3 {
		t.Fatalf("a database with no history has everything pending: %+v", p)
	}
	if _, err := d.Exec(ctx, "SELECT 1 FROM graft_migrations"); err == nil {
		t.Fatal("Pending and Status must not create the history table")
	}
	if done, err := m.UpTo(ctx, 2); err != nil || len(done) != 2 {
		t.Fatalf("%v %+v", err, done)
	}
	if p, _ := m.Pending(ctx); len(p) != 1 || p[0].Version != 3 {
		t.Fatalf("%+v", p)
	}
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	rev, err := m.DownTo(ctx, 1)
	if err != nil || len(rev) != 2 || rev[0].Version != 3 || rev[1].Version != 2 {
		t.Fatalf("newest first, stopping above 1: %v %+v", err, rev)
	}
	if st, _ := m.Status(ctx); !st[0].Applied || st[1].Applied || st[2].Applied {
		t.Fatalf("%+v", st)
	}
}

func TestDownFileEditIsAWarningNotAnError(t *testing.T) {
	d := newDB(t, migFS(baseMigs))
	ctx := context.Background()
	edited := with(baseMigs, "002_create_b.down.sql", "DROP TABLE b; -- changed")
	m, _ := newMigrator(d, migFS(edited))
	m.db = d
	rep, err := m.Check(ctx)
	if err != nil || rep.Pending != 0 {
		t.Fatalf("%v %+v", err, rep)
	}
	if len(rep.Problems) != 1 || rep.Problems[0].Kind != ProblemDownChecksum || !rep.Problems[0].Warning {
		t.Fatalf("%+v", rep.Problems)
	}
	if rep.Failed(false) || !rep.Failed(true) {
		t.Fatal("a down-file edit fails a strict check only")
	}
	if !rep.Migrations[1].DownDrift || rep.Migrations[1].Drift {
		t.Fatalf("%+v", rep.Migrations)
	}
	if _, err := m.Up(ctx); err != nil {
		t.Fatalf("Up must still run: %v", err)
	}
}

// A history table written by an earlier version has no down_checksum, dirty or
// snapshot columns. It is read as is, upgraded when migrations run, and its
// down checksums are filled in.
func TestLegacyHistoryTableIsUpgraded(t *testing.T) {
	d, _ := newDBMode(t, MigrationSet{}, "off", "test")
	ctx := context.Background()
	exec(t, d, `CREATE TABLE graft_migrations (version BIGINT PRIMARY KEY, name VARCHAR(255) NOT NULL, checksum VARCHAR(64) NOT NULL, applied_at TIMESTAMP NOT NULL)`)
	exec(t, d, "CREATE TABLE a (id INTEGER PRIMARY KEY, name TEXT)")
	set := migFS(map[string]string{"001_create_a.up.sql": baseMigs["001_create_a.up.sql"], "001_create_a.down.sql": baseMigs["001_create_a.down.sql"]})
	m, _ := newMigrator(d, set)
	exec(t, d, "INSERT INTO graft_migrations VALUES (1, 'create_a', ?, ?)", m.migs[0].Checksum, time.Now().UTC())

	rep, err := m.Check(ctx)
	if err != nil || rep.Pending != 0 || len(rep.Problems) != 0 {
		t.Fatalf("a legacy table must be readable read-only: %v %+v", err, rep)
	}
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	var down string
	if err := d.QueryRow(ctx, "SELECT down_checksum FROM graft_migrations WHERE version = 1").Scan(&down); err != nil || down != m.migs[0].DownChecksum {
		t.Fatalf("down checksum should be backfilled: %q %v", down, err)
	}
}

func TestNoTransactionDirectiveAndDirtyState(t *testing.T) {
	if !hasDirective("\n-- note\n-- graft:no-transaction\nCREATE INDEX x", "no-transaction") || hasDirective("CREATE TABLE t(); -- graft:no-transaction", "no-transaction") ||
		hasDirective("-- something else\nSELECT 1;\n-- graft:no-transaction", "no-transaction") {
		t.Fatal("the directive lives in the leading comment block only")
	}
	files := map[string]string{
		"001_ok.up.sql":    "CREATE TABLE ok (id INTEGER);",
		"002_bad.up.sql":   "-- graft:no-transaction\nCREATE TABLE half (id INTEGER); INSERT INTO nope VALUES (1);",
		"003_after.up.sql": "CREATE TABLE after (id INTEGER);",
	}
	d, err := newDBMode(t, migFS(files), "on", "test")
	if err == nil || !strings.Contains(err.Error(), "left marked dirty") {
		t.Fatalf("a failing no-transaction migration says it is dirty: %v", err)
	}
	ctx, m := context.Background(), d.Migrator()
	st, _ := m.Status(ctx)
	if len(st) != 3 || !st[0].Applied || !st[1].Dirty || st[2].Applied {
		t.Fatalf("%+v", st)
	}
	if _, err := d.Exec(ctx, "SELECT 1 FROM half"); err != nil {
		t.Fatal("outside a transaction the first statement stays")
	}
	if _, err := m.Up(ctx); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("Up must refuse while a migration is dirty: %v", err)
	}
	if err := m.Resolve(ctx, 1, true); err == nil {
		t.Fatal("only a dirty migration can be resolved")
	}
	// the change did not complete: say so, fix the schema by hand, and let it run again
	if err := m.Resolve(ctx, 2, false); err != nil {
		t.Fatal(err)
	}
	exec(t, d, "DROP TABLE half")
	m.migs[1].Up = "CREATE TABLE half (id INTEGER);" // a corrected file, as the next release would ship
	m.migs[1].Checksum = sum(m.migs[1].Up)
	if done, err := m.Up(ctx); err != nil || len(done) != 2 {
		t.Fatalf("%v %+v", err, done)
	}

	// resolving as applied keeps the row and records the file's checksum
	d2, _ := newDBMode(t, migFS(files), "on", "test")
	if err := d2.Migrator().Resolve(ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	if st, _ := d2.Migrator().Status(ctx); !st[1].Applied || st[1].Dirty {
		t.Fatalf("%+v", st)
	}
}

func TestCheckReportsEverything(t *testing.T) {
	d := newDB(t, migFS(baseMigs))
	ctx := context.Background()
	edited := with(baseMigs, "001_create_a.up.sql", "CREATE TABLE a (id INTEGER);", "004_new.up.sql", "SELECT 1;", "000_late.up.sql", "SELECT 2;")
	delete(edited, "002_create_b.up.sql")
	delete(edited, "002_create_b.down.sql")
	m, _ := newMigrator(d, migFS(edited))
	rep, err := m.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[ProblemKind]bool{}
	for _, p := range rep.Problems {
		kinds[p.Kind] = true
	}
	for _, k := range []ProblemKind{ProblemChecksum, ProblemMissingFile, ProblemOutOfOrder} {
		if !kinds[k] {
			t.Fatalf("missing %s in %+v", k, rep.Problems)
		}
	}
	if rep.Pending != 2 || rep.Err() == nil || !strings.Contains(rep.Err().Error(), "pending") {
		t.Fatalf("%+v", rep)
	}
	var missing bool
	for _, st := range rep.Migrations {
		missing = missing || (st.Missing && st.Version == 2 && st.Name == "create_b") // listed with its recorded name
	}
	if !missing {
		t.Fatalf("%+v", rep.Migrations)
	}
}

func TestSchemaDriftIsDetectedAndAccepted(t *testing.T) {
	d := newDB(t, migFS(baseMigs))
	ctx, m := context.Background(), d.Migrator()
	if rep, _ := m.Check(ctx); len(rep.Problems) != 0 {
		t.Fatalf("a freshly migrated database has no drift: %+v", rep.Problems)
	}
	exec(t, d, "ALTER TABLE a ADD COLUMN sneaky TEXT")      // a manual change
	exec(t, d, "CREATE TABLE by_another_tool (id INTEGER)") // not ours: ignored
	exec(t, d, "CREATE TABLE graft_jobs_like (id INTEGER)") // the framework's own: ignored
	rep, _ := m.Check(ctx)
	if len(rep.SchemaDrift) != 1 || rep.SchemaDrift[0].Object != "table:a" || rep.SchemaDrift[0].Change != "changed" {
		t.Fatalf("%+v", rep.SchemaDrift)
	}
	if !rep.Failed(false) {
		t.Fatal("schema drift fails a check")
	}
	exec(t, d, "DROP TABLE b")
	if rep, _ := m.Check(ctx); len(rep.SchemaDrift) != 2 {
		t.Fatalf("a dropped table is drift too: %+v", rep.SchemaDrift)
	}
	if err := m.AcceptSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if rep, _ := m.Check(ctx); len(rep.Problems) != 0 {
		t.Fatalf("accepted: %+v", rep.Problems)
	}
	// a new migration re-records the fingerprint
	more, _ := newMigrator(d, migFS(with(baseMigs, "003_c.up.sql", "CREATE TABLE c (id INTEGER);")))
	if _, err := more.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if rep, _ := more.Check(ctx); len(rep.Problems) != 0 || rep.Pending != 0 {
		t.Fatalf("%+v", rep)
	}
}

func TestMigrateModes(t *testing.T) {
	t.Run("check refuses pending migrations", func(t *testing.T) {
		_, err := newDBMode(t, migFS(baseMigs), "check", "prod")
		if err == nil || !strings.Contains(err.Error(), "2 migration(s) pending") || !strings.Contains(err.Error(), "graft migrate up") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("check passes on a migrated database and never writes", func(t *testing.T) {
		d, err := newDBMode(t, MigrationSet{}, "off", "test")
		if err != nil {
			t.Fatal(err)
		}
		// migrate a database with one instance, then check it with another that shares it
		cfg := d.cfg
		cfg.Migrate = "on"
		up, err := New(cfg, quiet, "test", migFS(baseMigs))
		if err != nil || up.Start(context.Background()) != nil {
			t.Fatal(err)
		}
		cfg.Migrate = "check"
		chk, err := New(cfg, quiet, "prod", migFS(baseMigs))
		if err != nil {
			t.Fatal(err)
		}
		if err := chk.Start(context.Background()); err != nil {
			t.Fatalf("%v", err)
		}
	})
	t.Run("check refuses an edited migration", func(t *testing.T) {
		d := newDB(t, migFS(baseMigs))
		cfg := d.cfg
		cfg.Migrate = "check"
		chk, _ := New(cfg, quiet, "prod", migFS(with(baseMigs, "001_create_a.up.sql", "CREATE TABLE a (id INTEGER);")))
		if err := chk.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "edited after it was applied") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("off starts anyway and counts what is pending", func(t *testing.T) {
		d, err := newDBMode(t, migFS(baseMigs), "off", "prod")
		if err != nil {
			t.Fatal(err)
		}
		if g := metric(d, "db_migrations_pending"); g != 2 {
			t.Fatalf("pending gauge = %v", g)
		}
	})
	t.Run("an unknown mode is a config error", func(t *testing.T) {
		cfg := config.FromMap(map[string]any{"database": map[string]any{"driver": "sqlite", "dsn": "file:x?mode=memory", "migrate": "sometimes"}})
		if _, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), Module()); err == nil || !strings.Contains(err.Error(), "database.migrate") {
			t.Fatalf("%v", err)
		}
	})
}

func metric(d *DB, name string) float64 {
	for _, s := range d.Metrics() {
		if s.Name == name {
			return s.Value
		}
	}
	return -1
}

func TestMigrationMetrics(t *testing.T) {
	d := newDB(t, migFS(baseMigs))
	if metric(d, "db_migrations_pending") != 0 || metric(d, "db_migrations_problems") != 0 || metric(d, "db_migrations_dirty") != 0 {
		t.Fatalf("%+v", d.Metrics())
	}
	exec(t, d, "ALTER TABLE a ADD COLUMN x TEXT")
	if _, err := d.Migrator().Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if metric(d, "db_migrations_warnings") != 1 {
		t.Fatal("schema drift shows as a warning gauge")
	}
}

func TestMigrateTool(t *testing.T) {
	run := func(d *DB, args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := d.RunTool(context.Background(), "migrate", args, &out)
		if !handled {
			t.Fatal("the default database handles migrate")
		}
		return out.String(), err
	}
	d, _ := newDBMode(t, migFS(baseMigs), "off", "test")
	if out, err := run(d, "up", "--dry-run"); err != nil || !strings.Contains(out, "would apply 1_create_a") || !strings.Contains(out, "2 migration(s) would be applied") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := run(d, "check"); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("check fails while migrations are pending: %v", err)
	}
	if out, err := run(d, "up", "--to", "1"); err != nil || !strings.Contains(out, "applied 1_create_a") || strings.Contains(out, "2_create_b") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run(d, "up"); err != nil || !strings.Contains(out, "applied 2_create_b") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run(d, "status"); err != nil || !strings.Contains(out, "create_b") || strings.Contains(out, "pending") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run(d, "status", "--json"); err != nil || !strings.Contains(out, `"applied": true`) {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run(d, "check"); err != nil || !strings.Contains(out, "ok:") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run(d, "down", "--dry-run"); err != nil || !strings.Contains(out, "would revert 2_create_b") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run(d, "down", "2"); err != nil || !strings.Contains(out, "reverted 1_create_a") {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := run(d, "frobnicate"); err == nil {
		t.Fatal("unknown command")
	}
	if _, err := run(d, "up", "--nope"); err == nil {
		t.Fatal("unknown flag")
	}
	if handled, _ := d.RunTool(context.Background(), "other", nil, &bytes.Buffer{}); handled {
		t.Fatal("only migrate is ours")
	}
	if handled, _ := d.RunTool(context.Background(), "migrate", []string{"up", "--datasource", "reporting"}, &bytes.Buffer{}); handled {
		t.Fatal("a named datasource is for the Datasources component")
	}
}

func TestMigrateToolGuardsProdHistoryRewrites(t *testing.T) {
	d, _ := newDBMode(t, migFS(baseMigs), "on", "test")
	d.profile = "prod"
	for _, args := range [][]string{{"down"}, {"resolve", "1", "--applied"}, {"accept-schema"}} {
		var out bytes.Buffer
		if _, err := d.RunTool(context.Background(), "migrate", args, &out); err == nil || !strings.Contains(err.Error(), "--yes") {
			t.Fatalf("%v needs --yes in prod: %v", args, err)
		}
	}
	var out bytes.Buffer
	if _, err := d.RunTool(context.Background(), "migrate", []string{"down", "--yes"}, &out); err != nil || !strings.Contains(out.String(), "reverted 2_create_b") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

// The tool reaches the database through the application, as the CLI does.
func TestMigrateToolThroughTheApp(t *testing.T) {
	cfg := config.FromMap(map[string]any{"database": map[string]any{
		"driver": "sqlite", "dsn": fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1)),
		"datasources": map[string]any{"reporting": map[string]any{"driver": "sqlite", "dsn": fmt.Sprintf("file:t%d?mode=memory&cache=shared", dbSeq.Add(1))}}}})
	t.Setenv(graft.EnvTool, "migrate up")
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), graft.Profile("prod"),
		Module(WithMigrations(migFS(baseMigs).FS, "migrations"), WithDatasource("reporting", DatasourceMigrations(migFS(map[string]string{"001_r.up.sql": "CREATE TABLE r (id INTEGER);"}).FS, "migrations"))))
	if err != nil {
		t.Fatal(err)
	}
	// toolMode is unexported; Run would exit the process, so drive the components the way it does
	var found int
	for _, inst := range app.Container().Instances() {
		if r, ok := inst.(graft.ToolRunner); ok {
			found++
			var out bytes.Buffer
			handled, err := r.RunTool(context.Background(), "migrate", []string{"up", "--datasource", "all"}, &out)
			if handled {
				if err != nil || !strings.Contains(out.String(), "== datasource reporting") || !strings.Contains(out.String(), "1_r") {
					t.Fatalf("%v\n%s", err, out.String())
				}
				return
			}
		}
	}
	t.Fatalf("no ToolRunner handled --datasource all (saw %d)", found)
}
