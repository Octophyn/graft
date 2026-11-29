package db

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

func dsConfig(extra map[string]any) *config.Config {
	ds := map[string]any{"reporting": map[string]any{
		"driver": "sqlite", "dsn": fmt.Sprintf("file:ds%d?mode=memory&cache=shared", dbSeq.Add(1)), "max_open_conns": 4, "max_idle_conns": 4}}
	for k, v := range extra {
		ds[k] = v
	}
	return config.FromMap(map[string]any{"database": map[string]any{
		"driver": "sqlite", "dsn": fmt.Sprintf("file:ds%d?mode=memory&cache=shared", dbSeq.Add(1)), "max_open_conns": 4, "max_idle_conns": 4,
		"datasources": ds}})
}

func startApp(t *testing.T, cfg *config.Config, opts ...ModuleOption) (*Datasources, *graft.App, error) {
	t.Helper()
	var ds *Datasources
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), graft.Profile("dev"), Module(opts...),
		graft.NewModule("t", graft.Invoke(func(d *Datasources) { ds = d })))
	if err != nil {
		return nil, nil, err
	}
	if err := app.Start(context.Background()); err != nil {
		return nil, nil, err
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	return ds, app, nil
}

func TestDatasourcesAreSeparateDatabases(t *testing.T) {
	mig := migFS(map[string]string{"001_r.up.sql": "CREATE TABLE only_in_reporting (id INTEGER PRIMARY KEY);"})
	ds, _, err := startApp(t, dsConfig(nil), WithDatasource("reporting", DatasourceMigrations(mig.FS, "migrations")))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rep, err := ds.Get("reporting")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rep.Exec(ctx, "INSERT INTO only_in_reporting (id) VALUES (1)"); err != nil {
		t.Fatalf("the datasource's own migrations must run: %v", err)
	}
	def := ds.MustGet("default")
	if def == rep {
		t.Fatal("default and reporting are different databases")
	}
	if _, err := def.Exec(ctx, "SELECT * FROM only_in_reporting"); err == nil {
		t.Fatal("the default database must not see the reporting table")
	}
	if got := strings.Join(ds.Names(), ","); got != "default,reporting" {
		t.Fatalf("names: %s", got)
	}
}

func TestDatasourceTransactionsDoNotCross(t *testing.T) {
	ds, _, err := startApp(t, dsConfig(nil), WithDatasource("reporting"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	def, rep := ds.MustGet("default"), ds.MustGet("reporting")
	exec(t, def, "CREATE TABLE t (id INTEGER)")
	exec(t, rep, "CREATE TABLE t (id INTEGER)")
	_ = def.Tx(ctx, func(ctx context.Context) error {
		exec2 := func(d *DB) {
			if _, err := d.Exec(ctx, "INSERT INTO t (id) VALUES (1)"); err != nil {
				t.Fatal(err)
			}
		}
		exec2(def)
		exec2(rep) // not in def's transaction: commits on its own
		return fmt.Errorf("roll back")
	})
	count := func(d *DB) (n int) {
		_ = d.QueryRow(ctx, "SELECT COUNT(*) FROM t").Scan(&n)
		return
	}
	if count(def) != 0 || count(rep) != 1 {
		t.Fatalf("a transaction belongs to one datasource: default=%d reporting=%d", count(def), count(rep))
	}
}

func TestUnknownDatasource(t *testing.T) {
	ds, _, err := startApp(t, dsConfig(nil), WithDatasource("reporting"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Get("nope"); err == nil || !strings.Contains(err.Error(), "default, reporting") {
		t.Fatalf("want the available names, got %v", err)
	}
}

func TestDeclaredButUnconfiguredFailsStartup(t *testing.T) {
	cfg := config.FromMap(map[string]any{"database": map[string]any{"driver": "sqlite", "dsn": "file:x?mode=memory", "max_open_conns": 2}})
	_, _, err := startApp(t, cfg, WithDatasource("reporting"))
	if err == nil || !strings.Contains(err.Error(), "database.datasources.reporting.driver") {
		t.Fatalf("want the missing key named, got %v", err)
	}
}

func TestDatasourceNameRules(t *testing.T) {
	for _, name := range []string{"default", "Bad Name", ""} {
		if _, _, err := startApp(t, dsConfig(nil), WithDatasource(name)); err == nil {
			t.Fatalf("%q must be rejected", name)
		}
	}
	if _, _, err := startApp(t, dsConfig(nil), WithDatasource("reporting"), WithDatasource("reporting")); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("a duplicate declaration must fail: %v", err)
	}
}

func TestUnreachableDatasourceFailsStartup(t *testing.T) {
	cfg := dsConfig(map[string]any{"reporting": map[string]any{"driver": "sqlite", "dsn": "file:/nonexistent-dir/x.db", "max_open_conns": 1, "max_idle_conns": 1}})
	_, _, err := startApp(t, cfg, WithDatasource("reporting"))
	if err == nil || !strings.Contains(err.Error(), `datasource "reporting"`) {
		t.Fatalf("startup must fail naming the datasource: %v", err)
	}
}

func TestDatasourceHealthAndMetrics(t *testing.T) {
	ds, _, err := startApp(t, dsConfig(nil), WithDatasource("reporting"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ds.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	ms := ds.Metrics()
	if len(ms) == 0 || ms[0].Labels["datasource"] != "reporting" {
		t.Fatalf("metrics must carry the datasource label: %+v", ms)
	}
	rep := ds.MustGet("reporting")
	_ = rep.Pool().Close()
	_ = rep.health.Close()
	if err := ds.HealthCheck(context.Background()); err == nil || !strings.Contains(err.Error(), "reporting") {
		t.Fatalf("health must name the failing datasource: %v", err)
	}
}

type fakeDialect struct{ sqlite }

func (fakeDialect) Name() string { return "fake" }

func TestWithDialectRegistersForConfigSelection(t *testing.T) {
	Module(WithDialect("fakedriver", fakeDialect{}))
	d, err := dialectFor("fakedriver")
	if err != nil || d.Name() != "fake" {
		t.Fatalf("dialect not registered: %v %v", d, err)
	}
}

func TestDefaultOnlyApplicationsStillWork(t *testing.T) {
	ds, _, err := startApp(t, dsConfig(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.Names()) != 1 || ds.MustGet("default") == nil {
		t.Fatalf("with no declared datasources only default exists: %v", ds.Names())
	}
}

func TestConfigInCode(t *testing.T) {
	// Defaults and validation still apply; code wins over the file layer.
	file := config.FromMap(map[string]any{"database": map[string]any{"driver": "sqlite", "dsn": "file:from-file?mode=memory"}})
	var got Config
	ds, _, err := startApp(t, file,
		WithConfig(Config{Driver: "sqlite", DSN: "file:from-code?mode=memory&cache=shared"}),
		WithDatasource("rep", DatasourceConfig(Config{Driver: "sqlite", DSN: "file:rep-code?mode=memory&cache=shared", MaxOpenConns: 3})))
	if err != nil {
		t.Fatal(err)
	}
	got = ds.MustGet("default").cfg
	if got.DSN != "file:from-code?mode=memory&cache=shared" || got.MaxOpenConns != 25 || got.Migrate != "auto" {
		t.Fatalf("%+v", got)
	}
	rep := ds.MustGet("rep")
	if rep.cfg.MaxOpenConns != 3 || rep.cfg.DSN != "file:rep-code?mode=memory&cache=shared" {
		t.Fatalf("%+v", rep.cfg)
	}
	if _, err := config.Bind[Config](config.FromMap(nil).Override(map[string]any{"database": Config{Driver: "sqlite"}.values()}, "code"), "database"); err == nil {
		t.Fatal("dsn is still required")
	}
}

func TestCodeConfigPrecedence(t *testing.T) {
	// graft.ConfigOverride is applied to the loaded config; db.WithConfig layers on top of it for the fields it sets.
	var ds *Datasources
	app, err := graft.New(graft.WithLogger(quiet), graft.Profile("dev"), graft.Args(),
		graft.ConfigOverride(map[string]any{"database": map[string]any{"driver": "sqlite", "dsn": "file:override?mode=memory", "max_open_conns": 7}}),
		Module(WithConfig(Config{Driver: "sqlite", DSN: "file:code?mode=memory"})),
		graft.NewModule("t", graft.Invoke(func(x *Datasources) { ds = x })))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())
	c := ds.MustGet("default").cfg
	t.Logf("dsn=%s max_open=%d", c.DSN, c.MaxOpenConns)
	if c.DSN != "file:code?mode=memory" || c.MaxOpenConns != 7 {
		t.Fatalf("code beats the override for fields it sets; the override fills the rest: %+v", c)
	}
}
