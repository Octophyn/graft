package nats

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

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

// The server's password changes (here: the server restarts with a new one)
// and the secret is rotated: the client reconnects with the new password.
func TestNATSFollowsARotatedPassword(t *testing.T) {
	first := startServerWith(t, func(o *natsserver.Options) { o.Username, o.Password = "app", "first-password" })
	src := &memSecrets{v: map[string]string{"nats": "first-password"}}
	dir := t.TempDir()
	yaml := "messaging:\n  nats:\n    url: " + first.ClientURL() + "\n    memory: true\n    user: app\n    password: ${mem://nats}\n"
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetSecretSource("mem", src)
	b, err := FromSection(c, "messaging.nats", nil)
	if err != nil {
		t.Fatal(err)
	}
	broker := b.(*Broker)
	defer broker.Close(context.Background())
	ctx := context.Background()
	if err := broker.HealthCheck(ctx); err != nil {
		t.Fatal(err)
	}

	p := first.Addr().(*net.TCPAddr).Port
	first.Shutdown()
	first.WaitForShutdown()
	startServerWith(t, func(o *natsserver.Options) {
		o.Port = p
		o.Username, o.Password = "app", "second-password"
	})
	src.set("nats", "second-password")
	c.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Millisecond})
	time.Sleep(5 * time.Millisecond)
	if err := c.RefreshSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for broker.HealthCheck(ctx) != nil {
		if time.Now().After(deadline) {
			t.Fatalf("not reconnected with the rotated password: %v", broker.HealthCheck(ctx))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestNATSRotationKeepsTheKindOfCredentials(t *testing.T) {
	l := &liveCreds{}
	l.cur.Store(&userPass{user: "app", password: "p1"})
	c := config.FromMap(map[string]any{"messaging": map[string]any{"nats": map[string]any{"url": "nats://x", "token": "t"}}})
	l.rebind(c, "messaging.nats")
	if u, p := l.userInfo(); u != "app" || p != "p1" {
		t.Fatalf("a switch from password to token is refused: %s %s", u, p)
	}
	c = config.FromMap(map[string]any{"messaging": map[string]any{"nats": map[string]any{"url": "nats://x", "user": "app", "password": "p2"}}})
	l.rebind(c, "messaging.nats")
	if _, p := l.userInfo(); p != "p2" {
		t.Fatalf("a new password is taken: %s", p)
	}
}
