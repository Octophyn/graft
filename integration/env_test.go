// Package integration runs Graft's backends against the real services
// (Postgres, MySQL, Redis, Kafka, NATS), started with scripts/services.sh.
//
// Every test skips when its GRAFT_IT_* variable is unset, so `go test ./...`
// stays green without containers. Set GRAFT_IT_REQUIRED=1 (make integration
// does) to turn a missing variable into a failure instead.
package integration

import (
	"io"
	"log/slog"
	"os"
	"testing"
)

// quiet is the logger the backends get; GRAFT_IT_LOG=1 sends it to stderr.
var quiet = func() *slog.Logger {
	if os.Getenv("GRAFT_IT_LOG") == "1" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}()

// need returns the value of an environment variable, or skips (fails when
// GRAFT_IT_REQUIRED=1) the test.
func need(t testing.TB, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		if os.Getenv("GRAFT_IT_REQUIRED") == "1" {
			t.Fatalf("%s is not set: start the services with scripts/services.sh up", name)
		}
		t.Skipf("%s not set: run scripts/services.sh up and eval \"$(scripts/services.sh env)\"", name)
	}
	return v
}
