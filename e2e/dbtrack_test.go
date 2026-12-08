package e2e

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
)

// Every database the tests open is tracked (GRAFT_DB_TRACK): a test that
// leaves one open fails with the stack that opened it.
func TestMain(m *testing.M) {
	os.Setenv("GRAFT_DB_TRACK", "1")
	os.Exit(m.Run())
}

// expectDatabasesClosed fails t if a database opened during t is still open
// when t ends. Register it before starting the application: cleanups run in
// reverse, so it runs after the application has stopped.
func expectDatabasesClosed(t *testing.T) {
	t.Helper()
	before := db.OpenDatabases()
	t.Cleanup(func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			var left []string
			for d, stack := range db.OpenDatabases() {
				if _, old := before[d]; !old {
					left = append(left, stack)
				}
			}
			if len(left) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("%d database(s) opened during the test are still open after it; opened at:\n%s",
					len(left), strings.Join(left, "\n----\n"))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}
