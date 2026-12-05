package kafka

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/Octophyn/graft/config"
)

// memSecrets is a secret source whose values the test changes.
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

func rotatingConfig(t *testing.T, yaml string, src *memSecrets) (*config.Config, func()) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetSecretSource("mem", src); err != nil {
		t.Fatal(err)
	}
	return c, func() {
		t.Helper()
		c.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Millisecond})
		time.Sleep(5 * time.Millisecond)
		if err := c.RefreshSecrets(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// The broker's SCRAM password is changed and the secret rotated: connections
// opened from then on authenticate with the new password, without a restart.
func TestKafkaFollowsARotatedPassword(t *testing.T) {
	cl, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.EnableSASL(), kfake.Superuser("SCRAM-SHA-256", "app", "first-password"))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	src := &memSecrets{v: map[string]string{"kafka": "first-password", "other": "x"}}
	c, rotate := rotatingConfig(t, "messaging:\n  kafka:\n    brokers: ["+cl.ListenAddrs()[0]+"]\n"+
		"    sasl_mechanism: SCRAM-SHA-256\n    sasl_username: app\n    sasl_password: ${mem://kafka}\n"+
		"other: ${mem://other}\n", src)
	o, err := OptionsFromSection(c, "messaging.kafka", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ping := func(opts []kgo.Opt) error {
		k, err := kgo.NewClient(opts...)
		if err != nil {
			return err
		}
		defer k.Close()
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return k.Ping(pctx)
	}
	if err := ping(o.baseOpts()); err != nil {
		t.Fatalf("with the first password: %v", err)
	}
	admin, _ := kgo.NewClient(o.baseOpts()...)
	defer admin.Close()
	if _, err := kadm.NewClient(admin).AlterUserSCRAMs(ctx, nil, []kadm.UpsertSCRAM{{User: "app", Mechanism: kadm.ScramSha256, Iterations: 4096, Password: "second-password"}}); err != nil {
		t.Fatal(err)
	}
	stale := []kgo.Opt{kgo.SeedBrokers(o.Brokers...), kgo.SASL(scram.Auth{User: "app", Pass: "first-password"}.AsSha256Mechanism())}
	if err := ping(stale); err == nil {
		t.Fatal("the broker must refuse the old password")
	}

	src.set("kafka", "second-password")
	rotate()
	if err := ping(o.baseOpts()); err != nil {
		t.Fatalf("after rotation, a new connection uses the new password: %v", err)
	}

	// A rotation of another secret leaves the mechanism alone.
	rm := findMech(t, o)
	before := rm.cur.Load()
	src.set("other", "y")
	rotate()
	if rm.cur.Load() != before {
		t.Fatal("an unrelated rotation must not rebuild the SASL mechanism")
	}
	o.stopRotation()
}

func findMech(t *testing.T, o Options) *rotatingMech {
	t.Helper()
	if o.rotating == nil {
		t.Fatal("no rotating mechanism")
	}
	return o.rotating
}

// A rotation cannot switch the mechanism; the current one stays.
func TestKafkaRotationKeepsTheMechanism(t *testing.T) {
	src := &memSecrets{v: map[string]string{"kafka": "first-password"}}
	yaml := func(mech string) string {
		return "messaging:\n  kafka:\n    brokers: [localhost:1]\n    sasl_mechanism: " + mech +
			"\n    sasl_username: app\n    sasl_password: ${mem://kafka}\n"
	}
	c, _ := rotatingConfig(t, yaml("PLAIN"), src)
	o, err := OptionsFromSection(c, "messaging.kafka", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.stopRotation()
	rm := o.rotating
	rm.key = "changed" // as if the settings differed
	c2, _ := rotatingConfig(t, yaml("SCRAM-SHA-512"), src)
	rm.rebind(c2, "messaging.kafka", nil)
	if rm.Name() != "PLAIN" || !strings.Contains(rm.key, "changed") {
		t.Fatalf("mechanism switched to %s", rm.Name())
	}
}
