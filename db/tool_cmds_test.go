package db

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDBToolSeedSchemaAndRedo(t *testing.T) {
	d := newDB(t, migFS(map[string]string{
		"001_items.up.sql":   "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);",
		"001_items.down.sql": "DROP TABLE items;",
	}))
	ctx := context.Background()
	run := func(name string, args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := d.RunTool(ctx, name, args, &out)
		if !handled {
			t.Fatalf("%s %v not handled", name, args)
		}
		return out.String(), err
	}
	seed := filepath.Join(t.TempDir(), "seed.sql")
	if err := os.WriteFile(seed, []byte("INSERT INTO items (id, name) VALUES (1, 'one');\nINSERT INTO items (id, name) VALUES (2, 'two');"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := run("db", "seed", seed); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("seed without --yes: %v", err)
	}
	if out, err := run("db", "seed", seed, "--yes"); err != nil || !strings.Contains(out, "seeded") {
		t.Fatalf("seed: %v\n%s", err, out)
	}
	var n int
	if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&n); err != nil || n != 2 {
		t.Fatalf("seeded rows: %d %v", n, err)
	}
	if out, err := run("db", "schema"); err != nil || !strings.Contains(out, "table:items") || !strings.Contains(out, "CREATE TABLE items") {
		t.Fatalf("schema: %v\n%s", err, out)
	}
	if out, err := run("migrate", "redo"); err != nil || !strings.Contains(out, "reverted") || !strings.Contains(out, "applied") {
		t.Fatalf("redo: %v\n%s", err, out)
	}
	if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&n); err != nil || n != 0 {
		t.Fatalf("after redo the table is new: %d %v", n, err)
	}
}

func TestTenantsToolMigratesEachTenant(t *testing.T) {
	// Files, not shared in-memory databases: each command opens and closes its
	// own connection, and an in-memory database ends with its last one.
	cfg := Config{Driver: "sqlite", DSN: "file:" + filepath.Join(t.TempDir(), "tenant_{tenant}.db"),
		MaxOpenConns: 2, MaxIdleConns: 2, PingTimeout: time.Second, Migrate: "off"}
	tdb, err := NewTenantDBs(cfg, quiet, "test", migFS(map[string]string{"001_t.up.sql": "CREATE TABLE t (id INTEGER);"}))
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Stop(context.Background())
	var out bytes.Buffer
	if _, err := tdb.RunTool(context.Background(), "tenants", []string{"migrate", "acme"}, &out); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("without --yes: %v", err)
	}
	if _, err := tdb.RunTool(context.Background(), "tenants", []string{"migrate", "acme", "../x", "--yes"}, &out); err == nil || !strings.Contains(out.String(), "not a valid tenant id") || !strings.Contains(out.String(), "1 migration(s) applied") {
		t.Fatalf("an invalid id is reported: %v\n%s", err, out.String())
	}
	out.Reset()
	if _, err := tdb.RunTool(context.Background(), "tenants", []string{"status", "acme"}, &out); err != nil || !strings.Contains(out.String(), "applied") {
		t.Fatalf("status after migrate: %v\n%s", err, out.String())
	}
}

func TestDBToolQuery(t *testing.T) {
	d := newDB(t, migFS(map[string]string{"001_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT);"}))
	ctx := context.Background()
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		_, err := d.RunTool(ctx, "db", append([]string{"query"}, args...), &out)
		return out.String(), err
	}
	if _, err := run("INSERT", "INTO", "items", "VALUES", "(1,", "'a')"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("a write without --yes: %v", err)
	}
	if out, err := run("INSERT INTO items VALUES (1, 'a'), (2, NULL), (3, 'c')", "--yes"); err != nil || !strings.Contains(out, "3 row(s) affected") {
		t.Fatalf("insert: %v %s", err, out)
	}
	out, err := run("SELECT", "id,", "name", "FROM", "items", "ORDER", "BY", "id;")
	if err != nil || !strings.Contains(out, "id  name") || !strings.Contains(out, "2   NULL") || !strings.Contains(out, "(3 row(s))") {
		t.Fatalf("select: %v\n%s", err, out)
	}
	if out, err := run("SELECT id FROM items ORDER BY id", "--limit", "2"); err != nil || !strings.Contains(out, "first 2 rows") || strings.Contains(out, "3\n") {
		t.Fatalf("limit: %v\n%s", err, out)
	}
	if out, err := run("SELECT name FROM items WHERE id = 3", "--json"); err != nil || !strings.Contains(out, `"name": "c"`) {
		t.Fatalf("json: %v\n%s", err, out)
	}
	// A read runs in a transaction that is rolled back.
	if !readOnlyStatement("  with x as (select 1) select * from x") || readOnlyStatement("DELETE FROM items") || readOnlyStatement("") {
		t.Fatal("readOnlyStatement")
	}
	if _, err := run(); err == nil {
		t.Fatal("empty query accepted")
	}
}
