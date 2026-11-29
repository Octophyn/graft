package integration

// TLS and authentication against the real services, configured the way an
// application configures them: through configuration keys, not code. The
// listeners and the throwaway CA come from scripts/services.sh up.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gredis "github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/kafka"
	"github.com/Octophyn/graft/messaging/messagingtest"
	gnats "github.com/Octophyn/graft/messaging/nats"
)

func cert(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(need(t, "GRAFT_IT_CERTS"), name)
}

// otherCA is a CA the servers' certificates were not signed by.
func otherCA(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "other-ca.pem")
	// Any valid certificate that is not the test CA: the client certificate.
	b, err := os.ReadFile(cert(t, "client.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPostgresOverVerifiedTLS(t *testing.T) {
	d := engines[0].open(t, need(t, "GRAFT_IT_PG_TLS_DSN"), db.MigrationSet{})
	var ssl bool
	var version string
	if err := d.QueryRow(context.Background(), "SELECT ssl, version FROM pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&ssl, &version); err != nil {
		t.Fatal(err)
	}
	if !ssl {
		t.Fatal("the connection must be encrypted")
	}
	t.Logf("postgres: %s", version)

	bad := strings.Replace(need(t, "GRAFT_IT_PG_TLS_DSN"), "sslrootcert="+cert(t, "ca.pem"), "sslrootcert="+otherCA(t), 1)
	cfg := engines[0].cfg(bad)
	cfg.PingTimeout = 3 * time.Second
	bd, err := db.New(cfg, quiet, "test", db.MigrationSet{})
	if err == nil {
		err = bd.Start(context.Background())
		_ = bd.Stop(context.Background())
	}
	if err == nil {
		t.Fatal("a server certificate from another CA must be refused")
	}
}

func redisTLSConfig(t *testing.T, extra map[string]any) *config.Config {
	t.Helper()
	section := map[string]any{"addrs": []any{need(t, "GRAFT_IT_REDIS_TLS_ADDR")}, "key_prefix": uniq(t), "dial_timeout": "2s"}
	for k, v := range extra {
		section[k] = v
	}
	return config.FromMap(map[string]any{"cache": map[string]any{"redis": section}})
}

func TestRedisOverMutualTLSFromConfig(t *testing.T) {
	ctx := context.Background()
	s, err := gredis.FromConfig(redisTLSConfig(t, map[string]any{
		"tls_ca_file": cert(t, "ca.pem"), "tls_cert_file": cert(t, "client.pem"), "tls_key_file": cert(t, "client-key.pem"),
	}), quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Set(ctx, "k", []byte("over tls"), time.Minute); err != nil {
		t.Fatalf("mutual TLS with the files from config: %v", err)
	}
	if v, ok, err := s.Get(ctx, "k"); err != nil || !ok || string(v) != "over tls" {
		t.Fatalf("%q %v %v", v, ok, err)
	}

	refused := func(what string, extra map[string]any) {
		t.Helper()
		s, err := gredis.FromConfig(redisTLSConfig(t, extra), quiet)
		if err != nil {
			return // refused at startup: also fine
		}
		defer s.Close()
		if err := s.HealthCheck(ctx); err == nil {
			t.Fatalf("%s must be refused", what)
		}
	}
	refused("a client without a certificate (the server requires one)", map[string]any{"tls_ca_file": cert(t, "ca.pem")})
	refused("a server certificate from another CA", map[string]any{
		"tls_ca_file": otherCA(t), "tls_cert_file": cert(t, "client.pem"), "tls_key_file": cert(t, "client-key.pem")})
	refused("tls: true with only the system roots", map[string]any{"tls": true})

	if _, err := gredis.FromConfig(redisTLSConfig(t, map[string]any{"tls_cert_file": cert(t, "client.pem")}), quiet); err == nil ||
		!strings.Contains(err.Error(), "cache.redis") || !strings.Contains(err.Error(), "together") {
		t.Fatalf("a half-configured client certificate fails startup, naming the section: %v", err)
	}
}

func kafkaSASLConfig(t *testing.T, extra map[string]any) *config.Config {
	t.Helper()
	section := map[string]any{"brokers": []any{need(t, "GRAFT_IT_KAFKA_SASL_BROKERS")}, "tls_ca_file": cert(t, "ca.pem"),
		"sasl_mechanism": "PLAIN", "sasl_username": "graft", "sasl_password": "graft-secret",
		"ack_interval": "100ms", "session_timeout": "6s"}
	for k, v := range extra {
		section[k] = v
	}
	return config.FromMap(map[string]any{"messaging": map[string]any{"kafka": section}})
}

// roundTrip publishes one message and waits for a fresh group to receive it.
func roundTrip(t *testing.T, b messaging.Broker) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	topic := messagingtest.Topic(t)
	got := make(chan string, 1)
	sub, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "tls", StartAt: messaging.Earliest},
		func(_ context.Context, d messaging.Delivery) { _ = d.Ack(); got <- string(d.Message.Body) })
	if err != nil {
		return err
	}
	defer func() { _ = sub.Close(context.Background()) }()
	if err := b.Publish(ctx, messaging.Message{Topic: topic, Key: "k", Body: []byte("secured")}); err != nil {
		return err
	}
	select {
	case body := <-got:
		if body != "secured" {
			return errors.New("wrong body: " + body)
		}
		return nil
	case <-ctx.Done():
		return errors.New("no delivery")
	}
}

func TestKafkaOverTLSWithSASLFromConfig(t *testing.T) {
	b, err := kafka.FromConfig(kafkaSASLConfig(t, nil), quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if err := roundTrip(t, b); err != nil {
		t.Fatalf("publish and consume over SASL_SSL: %v", err)
	}

	wrong, err := kafka.FromConfig(kafkaSASLConfig(t, map[string]any{"sasl_password": "wrong"}), quiet)
	if err == nil {
		defer wrong.Close(context.Background())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = wrong.Publish(ctx, messaging.Message{Topic: messagingtest.Topic(t), Body: []byte("x")})
	}
	if err == nil {
		t.Fatal("a wrong SASL password must be refused")
	}
	if _, err := kafka.FromConfig(kafkaSASLConfig(t, map[string]any{"sasl_mechanism": "GSSAPI"}), quiet); err == nil ||
		!strings.Contains(err.Error(), "not supported") {
		t.Fatalf("an unsupported mechanism fails startup: %v", err)
	}
}

func natsTLSConfig(t *testing.T, extra map[string]any) *config.Config {
	t.Helper()
	section := map[string]any{"url": need(t, "GRAFT_IT_NATS_TLS_URL"), "memory": true, "ack_wait": "2s",
		"tls_ca_file": cert(t, "ca.pem"), "tls_cert_file": cert(t, "client.pem"), "tls_key_file": cert(t, "client-key.pem"),
		"user": "graft", "password": "graft-secret"}
	for k, v := range extra {
		if v == nil {
			delete(section, k)
		} else {
			section[k] = v
		}
	}
	return config.FromMap(map[string]any{"messaging": map[string]any{"nats": section}})
}

func TestNATSOverMutualTLSWithCredentialsFromConfig(t *testing.T) {
	b, err := gnats.FromConfig(natsTLSConfig(t, nil), quiet)
	if err != nil {
		t.Fatalf("connect with TLS files and a user from config: %v", err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if err := roundTrip(t, b); err != nil {
		t.Fatalf("publish and consume: %v", err)
	}
	for what, extra := range map[string]map[string]any{
		"a wrong password":                     {"password": "wrong"},
		"no client certificate":                {"tls_cert_file": nil, "tls_key_file": nil},
		"a server certificate from another CA": {"tls_ca_file": otherCA(t)},
	} {
		if b, err := gnats.FromConfig(natsTLSConfig(t, extra), quiet); err == nil {
			_ = b.Close(context.Background())
			t.Errorf("%s must be refused", what)
		}
	}
	if _, err := gnats.FromConfig(natsTLSConfig(t, map[string]any{"token": "t"}), quiet); err == nil || !strings.Contains(err.Error(), "one kind of credentials") {
		t.Fatalf("two kinds of credentials fail startup: %v", err)
	}
}
