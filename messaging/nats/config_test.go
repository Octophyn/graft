package nats

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		opts, err := connectOptions(tc.cfg)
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
