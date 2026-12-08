package redis

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Octophyn/graft/config"
)

type memSecrets struct {
	mu sync.Mutex
	v  map[string]string
}

func (m *memSecrets) Fetch(_ context.Context, ref string) (config.SecretValue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return config.SecretValue{Value: m.v[ref]}, nil
}

func (m *memSecrets) set(ref, v string) { m.mu.Lock(); m.v[ref] = v; m.mu.Unlock() }

// The password changes on the server and the secret is rotated: connections
// opened from then on use the new password.
func TestRedisFollowsARotatedPassword(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireUserAuth("app", "first-password")
	src := &memSecrets{v: map[string]string{"redis": "first-password"}}
	dir := t.TempDir()
	yaml := "cache:\n  redis:\n    addrs: [" + mr.Addr() + "]\n    username: app\n    password: ${mem://redis}\n"
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetSecretSource("mem", src)
	s, err := FromSection(c, "cache.redis")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}

	// The password changes and every connection is dropped.
	mr.RequireUserAuth("app", "second-password")
	mr.Close()
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "k", []byte("v"), 0); err == nil {
		t.Fatal("before rotation, a new connection with the old password is refused")
	}

	src.set("redis", "second-password")
	c.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Millisecond})
	time.Sleep(5 * time.Millisecond)
	if err := c.RefreshSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "k", []byte("v"), 0); err != nil {
		t.Fatalf("after rotation: %v", err)
	}
}

func TestRedisRotationRefusesAnEmptyPassword(t *testing.T) {
	l := &liveCreds{}
	l.cur.Store(&[2]string{"app", "p1"})
	l.rebind(config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{"addrs": []any{"x:1"}}}}), "cache.redis")
	if _, p := l.get(); p != "p1" {
		t.Fatalf("an empty password must not replace the current one: %q", p)
	}
}
