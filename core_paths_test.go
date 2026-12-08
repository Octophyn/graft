package graft

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft/config"
)

// graft.Run in tool mode (GRAFT_TOOL): the application is wired, the command
// runs, and Run returns without serving. This is what every graft CLI
// operator command goes through.
func TestRunInToolMode(t *testing.T) {
	t.Setenv(EnvTool, "echo from the cli")
	out := captureStdout(t, func() {
		Run(quiet, NewModule("tools", Supply(echoTool{})))
	})
	if !strings.Contains(out, "from the cli") {
		t.Fatalf("tool output %q", out)
	}
}

func TestToolModeErrors(t *testing.T) {
	a, err := New(quiet, NewModule("tools", Supply(echoTool{})))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.runTool("   "); err == nil {
		t.Fatal("an empty command is an error")
	}
	if err := a.runTool("nosuch thing"); err == nil || !strings.Contains(err.Error(), `"nosuch"`) {
		t.Fatalf("an unknown command names itself: %v", err)
	}
	if err := a.runTool("echo fail"); err == nil {
		t.Fatal("a failing command fails")
	}
	t.Setenv(EnvTool, "")
	t.Setenv(EnvBuildDocs, t.TempDir())
	if done, err := a.toolMode(); !done || err == nil || !strings.Contains(err.Error(), "no documentation artifacts") {
		t.Fatalf("docs without a web module: done=%v err=%v", done, err)
	}
	t.Setenv(EnvBuildDocs, "")
	report := filepath.Join(t.TempDir(), "r.json")
	t.Setenv(EnvInspect, report)
	if done, err := a.toolMode(); !done || err != nil {
		t.Fatalf("inspect: done=%v err=%v", done, err)
	}
	if b, err := os.ReadFile(report); err != nil || !strings.Contains(string(b), `"modules"`) {
		t.Fatalf("report: %v %s", err, b)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	fn()
	_ = w.Close()
	return <-done
}

// The refresher runs while the application does: a rotated secret reaches a
// Dynamic value without a restart, and the step stops with the application.
func TestSecretsAreRefreshedWhileRunning(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte("svc:\n  token: ${mem://token}\nsecrets:\n  refresh_interval: 1s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	value := "first"
	src := NewModule("mem", SecretSource("mem", func(*config.Config, *slog.Logger) (config.SecretSource, error) {
		return config.SecretSourceFunc(func(context.Context, string) (config.SecretValue, error) {
			mu.Lock()
			defer mu.Unlock()
			return config.SecretValue{Value: value}, nil
		}), nil
	}))
	var live *config.Dynamic[secretUser]
	user := NewModule("user", Invoke(func(c *config.Config) (err error) {
		live, err = config.NewDynamic[secretUser](c, "svc")
		return err
	}))
	a, err := New(quiet, ConfigDir(dir), Profile("prod"), ShutdownTimeout(5*time.Second), src, user)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	mu.Lock()
	value = "second"
	mu.Unlock()
	deadline := time.Now().Add(10 * time.Second)
	for live.Get().Token != "second" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := live.Get().Token; got != "second" {
		t.Fatalf("the running application never saw the rotated secret: %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if a.State().String() != "stopped" {
		t.Fatalf("state %s", a.State())
	}
}

func TestSmallAccessors(t *testing.T) {
	a, err := New(quiet, Name("acc"), NewModule("m"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Info().Name != "acc" || a.Config() == nil || a.LogLevel() != nil {
		t.Fatalf("info %+v, config %v, level %v (nil with a custom logger)", a.Info(), a.Config(), a.LogLevel())
	}
	if NewModule("orders").Name() != "orders" {
		t.Fatal("module name")
	}
	if Property("a.b", "x").String() == "" {
		t.Fatal("a condition describes itself")
	}
	id := Identity{Roles: []string{"admin"}, Scopes: []string{"notes:write"}}
	if !id.HasRole("admin") || id.HasRole("root") || !id.HasScope("notes:write") || id.HasScope("notes:read") {
		t.Fatal("HasRole/HasScope")
	}
	attrs := []Attr{IntAttr("i", 1), Int64Attr("i64", 2), Float64Attr("f", 1.5), BoolAttr("b", true), StringAttr("s", "x")}
	if len(attrs) != 5 || attrs[2].Value != 1.5 {
		t.Fatalf("%+v", attrs)
	}
	// Without a tracer, a span is a no-op that accepts every call.
	_, span := StartSpan(context.Background(), SpanInternal, "op", attrs...)
	span.SetName("renamed")
	span.SetAttrs(BoolAttr("x", false))
	span.End(nil)

	b, err := New(Name("own-logger")) // the default logger: its level can be changed at runtime
	if err != nil {
		t.Fatal(err)
	}
	if b.LogLevel() == nil {
		t.Fatal("the default logger exposes its level")
	}
}
