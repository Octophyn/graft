// Package test boots a real Graft application inside a Go test.
//
//	func TestGetUser(t *testing.T) {
//	    app := test.Start(t, web.Module(), users.Module(),
//	        graft.OverrideAs[Mailer](NewFakeMailer))
//
//	    var u User
//	    app.GET("/users/1").ExpectStatus(200).JSON(&u)
//	}
//
// Start uses the "test" profile (config-test.yaml is picked up as usual), keeps
// the HTTP server off the network (requests go straight to the router, so tests
// are fast and parallel-safe), sends logs to the test output, stops the app
// when the test ends and fails the test if it left goroutines behind.
package test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/di"
	"github.com/Octophyn/graft/web"
)

// App is a started application plus the helpers to drive it.
type App struct {
	*graft.App
	t      testing.TB
	router *web.Router
	docs   *web.Docs

	leaksOK  bool
	descOnce sync.Once
	desc     *web.Descriptor
}

// Start builds and starts an application from the options (modules, overrides,
// configuration...) and registers cleanup that stops it. Any build or startup
// error fails the test immediately.
//
// Defaults, all of which the options can change: profile "test"; server.disabled
// (no port is opened; use Listen to open one); the log level is warn, or
// GRAFT_TEST_LOG=debug|info to see more.
func Start(t testing.TB, opts ...graft.Option) *App {
	t.Helper()
	base := []graft.Option{
		graft.Profile("test"),
		graft.WithLogger(logger(t)),
		graft.ConfigDefaults(map[string]any{"server": map[string]any{"disabled": true, "port": 0, "docs": map[string]any{"enabled": true}}}),
		graft.ShutdownTimeout(10 * time.Second),
	}
	before := goroutines()
	app, err := graft.New(append(base, opts...)...)
	if err != nil {
		t.Fatalf("test: building the application: %v", err)
	}
	a := &App{App: app, t: t}
	a.router, _ = di.Get[*web.Router](app.Container())
	a.docs, _ = di.Get[*web.Docs](app.Container())
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("test: starting the application: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := app.Stop(ctx); err != nil {
			t.Errorf("test: stopping the application: %v", err)
		}
		if !a.leaksOK {
			if leaked := leakedGoroutines(before, 2*time.Second); len(leaked) > 0 {
				t.Errorf("test: the application left %d goroutine(s) running after Stop (call AllowLeaks if that is expected):\n%s", len(leaked), joinStacks(leaked))
			}
		}
	})
	return a
}

// Listen makes the HTTP server bind a real, random port, for tests that need
// one (Addr is then available on *web.Server). Pass it to Start.
func Listen() graft.Option {
	return graft.ConfigOverride(map[string]any{"server": map[string]any{"disabled": false, "port": 0}})
}

// Config overrides configuration values, winning over files, environment and
// flags. Pass it to Start.
//
//	test.Config(map[string]any{"cache": map[string]any{"enabled": false}})
func Config(values map[string]any) graft.Option { return graft.ConfigOverride(values) }

// AllowLeaks turns off the goroutine-leak check for this app, for code that
// legitimately keeps background goroutines past Stop.
func (a *App) AllowLeaks() { a.leaksOK = true }

// Get resolves a component from the application's container, failing the test
// if it is not provided.
func Get[T any](t testing.TB, a *App) T {
	t.Helper()
	v, err := di.Get[T](a.Container())
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	return v
}

func logger(t testing.TB) *slog.Logger {
	lvl := slog.LevelWarn
	switch getenv("GRAFT_TEST_LOG") {
	case "debug":
		lvl = slog.LevelDebug
	case "info":
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: lvl}))
}

type testWriter struct{ t testing.TB }

func (w testWriter) Write(p []byte) (int, error) {
	// Logging after the test finished would panic; drop it instead.
	defer func() { _ = recover() }()
	w.t.Log(string(trimNL(p)))
	return len(p), nil
}

func trimNL(p []byte) []byte {
	for len(p) > 0 && (p[len(p)-1] == '\n' || p[len(p)-1] == '\r') {
		p = p[:len(p)-1]
	}
	return p
}

var _ io.Writer = testWriter{}
