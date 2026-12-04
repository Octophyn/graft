package cache

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestCacheToolInvalidatesSharedEntries(t *testing.T) {
	s := newMgrStore()
	m, _ := mgr(t, map[string]any{"cache": map[string]any{"driver": "flaky"}}, WithDriver(flakyDriver(s)))
	ctx := context.Background()
	for _, k := range []string{"users:1", "users:2", "raw-key"} {
		if err := s.Set(ctx, k, []byte("v"), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := m.RunTool(ctx, "cache", args, &out)
		if !handled {
			t.Fatalf("cache %v not handled", args)
		}
		return out.String(), err
	}
	if _, err := run("invalidate", "users", "1"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("without --yes: %v", err)
	}
	if out, err := run("invalidate", "users", "1", "--yes"); err != nil || !strings.Contains(out, "deleted users:1") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := run("delete-key", "raw-key", "--yes"); err != nil || !strings.Contains(out, "deleted raw-key") {
		t.Fatalf("%v\n%s", err, out)
	}
	for k, want := range map[string]bool{"users:1": false, "users:2": true, "raw-key": false} {
		if _, ok, _ := s.Get(ctx, k); ok != want {
			t.Errorf("%s present=%v, want %v", k, ok, want)
		}
	}
}
