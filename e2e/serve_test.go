package e2e

import (
	"context"
	"os"
	"testing"

	"github.com/Octophyn/graft"
)

// TestServe runs the test app as a server until it receives SIGINT or SIGTERM,
// for driving it from outside (bench/soak, curl). It is skipped unless
// GRAFT_E2E_SERVE is set. Configure it with environment variables
// (E2E_<SECTION>_<KEY>), since the test binary accepts no other flags:
//
//	cd e2e && GRAFT_E2E_SERVE=1 GRAFT_PROFILE=dev E2E_DATABASE_DSN='file:/tmp/soak.db?...' \
//	  go test -count=1 -run TestServe -timeout 0 .
func TestServe(t *testing.T) {
	if os.Getenv("GRAFT_E2E_SERVE") == "" {
		t.Skip("set GRAFT_E2E_SERVE=1 to run the test app as a server")
	}
	app, err := graft.New(append(appOptions(), graft.Args())...) // the test binary's flags are not for the app
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
}
