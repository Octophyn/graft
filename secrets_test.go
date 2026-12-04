package graft

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/di"
)

type secretUser struct{ Token string }

func TestSecretSourceFromAModule(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte("mem:\n  prefix: v-\nsvc:\n  token: ${mem://token}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	built := 0
	src := NewModule("mem-secrets", SecretSource("mem", func(cfg *config.Config, _ *slog.Logger) (config.SecretSource, error) {
		built++
		// A source reads its own settings from the configuration.
		type memCfg struct{ Prefix string }
		mc, err := config.Bind[memCfg](cfg, "mem")
		if err != nil {
			return nil, err
		}
		return config.SecretSourceFunc(func(_ context.Context, ref string) (config.SecretValue, error) {
			return config.SecretValue{Value: mc.Prefix + ref}, nil
		}), nil
	}))
	user := NewModule("user", Provide(func(c *config.Config) (*secretUser, error) {
		v, err := config.Bind[secretUser](c, "svc")
		return &v, err
	}), Invoke(func(*secretUser) {}))
	a, err := New(quiet, ConfigDir(dir), Profile("prod"), src, user)
	if err != nil {
		t.Fatal(err)
	}
	u, err := di.Get[*secretUser](a.Container())
	if err != nil || u.Token != "v-token" || built != 1 {
		t.Fatalf("%v %+v built %d", err, u, built)
	}
	if r := a.Inspect(); !strings.Contains(strings.Join(r.Startup, ","), "secrets") {
		t.Fatalf("an application that uses a secret refreshes it: %v", r.Startup)
	}
	// Without secrets there is no refresher.
	b, err := New(quiet, ConfigDir(t.TempDir()), Profile("prod"))
	if err != nil {
		t.Fatal(err)
	}
	if r := b.Inspect(); strings.Contains(strings.Join(r.Startup, ","), "secrets") {
		t.Fatalf("no secret, no refresher: %v", r.Startup)
	}
	// A secret whose scheme no module registers stops startup.
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte("svc:\n  token: ${nosuch://x}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(quiet, ConfigDir(dir), Profile("prod"), user); err == nil || !strings.Contains(err.Error(), "nosuch://") {
		t.Fatalf("want an error naming the scheme, got %v", err)
	}
}
