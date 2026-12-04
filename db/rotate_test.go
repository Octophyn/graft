package db

import (
	"context"
	stdsql "database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/di"
)

// The DSN comes from a secret; when the secret is rotated, new connections
// use the new value without a restart. Two SQLite files stand in for a
// database whose password changed.
func TestDatabaseFollowsARotatedDSN(t *testing.T) {
	dir := t.TempDir()
	dsnA, dsnB := "file:"+filepath.Join(dir, "a.db"), "file:"+filepath.Join(dir, "b.db")
	for dsn, mark := range map[string]string{dsnA: "a", dsnB: "b"} {
		raw, err := stdsql.Open("sqlite", dsn)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec("CREATE TABLE marker (v TEXT); INSERT INTO marker VALUES ('" + mark + "')"); err != nil {
			t.Fatal(err)
		}
		_ = raw.Close()
	}
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte("database:\n  driver: sqlite\n  dsn: ${mem://db#dsn}\n  migrate: \"off\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	current := `{"dsn":"` + dsnA + `"}`
	secrets := graft.NewModule("mem-secrets", graft.SecretSource("mem", func(*config.Config, *slog.Logger) (config.SecretSource, error) {
		return config.SecretSourceFunc(func(context.Context, string) (config.SecretValue, error) {
			mu.Lock()
			defer mu.Unlock()
			return config.SecretValue{Value: current}, nil
		}), nil
	}))
	cfg, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), secrets, Module())
	if err != nil {
		t.Fatal(err)
	}
	d, err := di.Get[*DB](app.Container())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	ctx := context.Background()
	mark := func() string {
		t.Helper()
		var v string
		if err := d.QueryRow(ctx, "SELECT v FROM marker").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := mark(); got != "a" {
		t.Fatalf("before rotation: %q", got)
	}
	for _, e := range cfg.Explain() {
		if e.Key == "database.dsn" && e.Value != "******" {
			t.Fatalf("a DSN from a secret is masked: %q", e.Value)
		}
	}

	mu.Lock()
	current = `{"dsn":"` + dsnB + `"}`
	mu.Unlock()
	cfg.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Millisecond})
	time.Sleep(5 * time.Millisecond) // the cached value is now due
	if err := cfg.RefreshSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mark(); got != "b" {
		t.Fatalf("after rotation new connections use the new DSN: %q", got)
	}
}
