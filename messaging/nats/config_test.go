package nats

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/config"
)

func TestConnectOptionsFromConfig(t *testing.T) {
	creds := filepath.Join(t.TempDir(), "app.creds")
	if err := os.WriteFile(creds, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cfg      Config
		n        int // options produced
		errMatch string
	}{
		{Config{}, 0, ""},
		{Config{User: "u", Password: "p"}, 1, ""},
		{Config{Token: "t"}, 1, ""},
		{Config{CredsFile: creds}, 1, ""},
		{Config{TLS: true, User: "u", Password: "p"}, 2, ""},
		{Config{User: "u"}, 0, "set together"},
		{Config{User: "u", Password: "p", Token: "t"}, 0, "one kind of credentials"},
		{Config{CredsFile: filepath.Join(t.TempDir(), "missing.creds")}, 0, "creds_file"},
		{Config{TLSCertFile: "client.pem"}, 0, "together"},
		{Config{NKeySeedFile: filepath.Join(t.TempDir(), "missing.nk")}, 0, "nkey_seed_file"},
		{Config{Token: "t", NKeySeedFile: creds}, 0, "nkey_seed_file"},
	} {
		opts, _, err := connectOptions(tc.cfg)
		switch {
		case tc.errMatch != "":
			if err == nil || !strings.Contains(err.Error(), tc.errMatch) {
				t.Errorf("%+v: %v, want an error with %q", tc.cfg, err, tc.errMatch)
			}
		case err != nil:
			t.Errorf("%+v: %v", tc.cfg, err)
		case len(opts) != tc.n:
			t.Errorf("%+v: %d options, want %d", tc.cfg, len(opts), tc.n)
		}
	}
}

func TestPingSettings(t *testing.T) {
	o, err := OptionsFromSection(config.FromMap(map[string]any{"messaging": map[string]any{"nats": map[string]any{"url": "nats://x:4222"}}}), "messaging.nats")
	if err != nil {
		t.Fatal(err)
	}
	if o.PingInterval != 20*time.Second || o.MaxPingsOut != 3 {
		t.Fatalf("defaults: %v %d", o.PingInterval, o.MaxPingsOut)
	}
	o, err = OptionsFromSection(config.FromMap(map[string]any{"messaging": map[string]any{"nats": map[string]any{
		"url": "nats://x:4222", "ping_interval": "5s", "max_pings_out": 2}}}), "messaging.nats")
	if err != nil || o.PingInterval != 5*time.Second || o.MaxPingsOut != 2 {
		t.Fatalf("configured: %v %d %v", o.PingInterval, o.MaxPingsOut, err)
	}
	b, err := New(Options{URL: startServer(t).ClientURL(), Memory: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	if b.nc.Opts.PingInterval != 20*time.Second || b.nc.Opts.MaxPingsOut != 3 {
		t.Fatalf("connection: %v %d", b.nc.Opts.PingInterval, b.nc.Opts.MaxPingsOut)
	}
}
