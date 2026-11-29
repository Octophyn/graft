package graft_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

type liveLimits struct {
	MaxBatch int `default:"1" validate:"min=1"`
}

func runWithDynamic(t *testing.T, opts ...graft.Option) (dir string, d *config.Dynamic[liveLimits], stop func(), app *graft.App) {
	t.Helper()
	dir = t.TempDir()
	put := func(n int) {
		_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("live:\n  max_batch: "+string(rune('0'+n))+"\n"), 0o600)
	}
	put(1)
	var err error
	app, err = graft.New(append([]graft.Option{graft.Name("t"), graft.Profile("test"), graft.ConfigDir(dir),
		graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		graft.NewModule("m", graft.ProvideDynamicConfig[liveLimits]("live"), graft.Invoke(func(x *config.Dynamic[liveLimits]) { d = x }))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	return dir, d, func() { cancel(); <-done }, app
}

func setBatch(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("live:\n  max_batch: "+string(rune('0'+n))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitBatch(t *testing.T, d *config.Dynamic[liveLimits], want int, within time.Duration) {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		if d.Get().MaxBatch == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("max_batch is %d, want %d after %v", d.Get().MaxBatch, want, within)
}

func TestWatchConfigReloadsAChangedFile(t *testing.T) {
	dir, d, stop, _ := runWithDynamic(t, graft.WatchConfig(time.Second))
	defer stop()
	if d.Get().MaxBatch != 1 {
		t.Fatal(d.Get())
	}
	time.Sleep(10 * time.Millisecond)
	setBatch(t, dir, 7)
	waitBatch(t, d, 7, 5*time.Second)
}

func TestSIGHUPReloads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGHUP")
	}
	dir, d, stop, _ := runWithDynamic(t)
	defer stop()
	setBatch(t, dir, 4)
	time.Sleep(1200 * time.Millisecond)
	if d.Get().MaxBatch != 1 {
		t.Fatal("without WatchConfig a file change alone must not reload")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitBatch(t, d, 4, 3*time.Second)
}

func TestReloadConfigReportsABrokenFile(t *testing.T) {
	dir, d, stop, app := runWithDynamic(t)
	defer stop()
	_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("live: [broken"), 0o600)
	if err := app.ReloadConfig(); err == nil {
		t.Fatal("a broken file is an error")
	}
	if d.Get().MaxBatch != 1 {
		t.Fatal("and changes nothing")
	}
}
