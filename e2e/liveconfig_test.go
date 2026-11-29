package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The test app's config, copied so the test can edit it.
func copyConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files, _ := filepath.Glob("config/*.yaml")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func editLimits(t *testing.T, dir, from, to string) {
	t.Helper()
	p := filepath.Join(dir, "config.yaml")
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), from) {
		t.Fatalf("config.yaml has no %q", from)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), from, to, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLiveConfigurationSample(t *testing.T) {
	dir := copyConfig(t)
	base, app := startAppIn(t, dir)
	url := base + "/api/v1/samples/limits"
	want(t, call(t, "GET", url, ""), 200, `"max_batch":50`, `"banner":"welcome"`, `"changes":0`)

	editLimits(t, dir, "max_batch: 50", "max_batch: 200")
	if err := app.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	want(t, call(t, "GET", url, ""), 200, `"max_batch":200`, `"changes":1`)

	// An edit that fails validation changes nothing, the banner included.
	editLimits(t, dir, "max_batch: 200", "max_batch: 0")
	editLimits(t, dir, "banner: welcome", "banner: rejected")
	if err := app.ReloadConfig(); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("an invalid edit must be rejected: %v", err)
	}
	want(t, call(t, "GET", url, ""), 200, `"max_batch":200`, `"banner":"welcome"`, `"changes":1`)
}
