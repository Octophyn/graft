package nats

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
)

// startServerWith starts an embedded JetStream server with extra options
// (users, NKeys, a token...).
func startServerWith(t *testing.T, mod func(*natsserver.Options)) *natsserver.Server {
	t.Helper()
	o := &natsserver.Options{Port: -1, JetStream: true, StoreDir: t.TempDir(), NoSigs: true, NoLog: true}
	mod(o)
	s, err := natsserver.NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(15 * time.Second) {
		t.Fatal("NATS server did not start")
	}
	t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
	return s
}

func seedFile(t *testing.T) (path, public string) {
	t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	seed, _ := kp.Seed()
	public, _ = kp.PublicKey()
	path = filepath.Join(t.TempDir(), "user.nk")
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, public
}

// A server that only knows a user's public NKey accepts the holder of the
// seed named by nkey_seed_file, and nobody else.
func TestNKeySeedFileAuthenticates(t *testing.T) {
	seed, public := seedFile(t)
	other, _ := seedFile(t)
	s := startServerWith(t, func(o *natsserver.Options) {
		o.Nkeys = []*natsserver.NkeyUser{{Nkey: public}}
	})
	open := func(seedPath string) (messaging.Broker, error) {
		return FromSection(config.FromMap(map[string]any{"messaging": map[string]any{"nats": map[string]any{
			"url": s.ClientURL(), "memory": true, "nkey_seed_file": seedPath}}}), "messaging.nats", nil)
	}
	b, err := open(seed)
	if err != nil {
		t.Fatal(err)
	}
	defer b.(*Broker).Close(context.Background())
	if err := b.(*Broker).HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := open(other); err == nil || !strings.Contains(strings.ToLower(err.Error()), "authorization") {
		t.Fatalf("an unknown NKey must be refused: %v", err)
	}
	if _, err := open(filepath.Join(t.TempDir(), "missing.nk")); err == nil || !strings.Contains(err.Error(), "nkey_seed_file") {
		t.Fatalf("a missing seed file is a configuration error: %v", err)
	}
}

// DriverWith lets code add what configuration cannot express; here the token
// comes from code, not from the config file.
func TestDriverWithAddsConnectOptions(t *testing.T) {
	s := startServerWith(t, func(o *natsserver.Options) { o.Authorization = "from-a-vault" })
	in := messaging.OpenInput{Broker: "default", Prefix: "messaging", Config: config.FromMap(map[string]any{
		"messaging": map[string]any{"nats": map[string]any{"url": s.ClientURL(), "memory": true}}})}

	if _, err := (driver{}).Open(context.Background(), in); err == nil {
		t.Fatal("without the token the server must refuse the connection")
	}
	d := driver{customize: func(in messaging.OpenInput, o *Options) error {
		o.Connect = append(o.Connect, natsgoToken("from-a-vault"))
		return nil
	}}
	b, err := d.Open(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	defer b.(*Broker).Close(context.Background())

	d.customize = func(messaging.OpenInput, *Options) error { return errors.New("vault sealed") }
	if _, err := d.Open(context.Background(), in); err == nil || !strings.Contains(err.Error(), "messaging.nats: vault sealed") {
		t.Fatalf("a customize error names the section: %v", err)
	}
}

func natsgoToken(tok string) natsgo.Option { return natsgo.Token(tok) }
