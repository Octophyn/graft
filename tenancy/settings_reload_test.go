package tenancy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Octophyn/graft/config"
)

type payments struct {
	Currency string `default:"EUR"`
	Limit    int    `validate:"min=1"`
}

// After a reload every tenant sees the new files, cached or not; an invalid
// edit to the common section is rejected and changes nothing.
func TestSettingsFollowReloadsForEveryTenant(t *testing.T) {
	dir := t.TempDir()
	write := func(y string) {
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("payments:\n  limit: 100\ntenants:\n  acme:\n    payments:\n      limit: 500\n")
	cfg, err := config.Load(config.Options{Dir: dir, Profile: "test", LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSettings[payments](cfg, "payments")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.ForTenant("acme"); v.Limit != 500 { // now cached
		t.Fatalf("acme: %+v", v)
	}
	write("payments:\n  limit: 200\ntenants:\n  acme:\n    payments:\n      limit: 600\n")
	if err := cfg.Reload(); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.ForTenant("acme"); v.Limit != 600 {
		t.Fatalf("a cached tenant must see the reload: %+v", v)
	}
	if v, _ := s.ForTenant("globex"); v.Limit != 200 {
		t.Fatalf("a tenant first seen after the reload sees the same files: %+v", v)
	}
	if v, _ := s.ForTenant(""); v.Limit != 200 {
		t.Fatalf("common: %+v", v)
	}
	write("payments:\n  limit: 0\n")
	if err := cfg.Reload(); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("an invalid common section must reject the reload: %v", err)
	}
	if v, _ := s.ForTenant("acme"); v.Limit != 600 {
		t.Fatalf("a rejected reload changes nothing: %+v", v)
	}
}
