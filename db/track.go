package db

import (
	"os"
	"runtime"
	"sync"
)

// Leak tracking for tests. With GRAFT_DB_TRACK set, every database opened
// records the stack that opened it until it is closed, so a test can report
// a database left open by where it came from, not by the goroutines it left
// behind. Off (and free) otherwise.

var openDBs sync.Map // *DB -> the stack that opened it

func trackOpen(d *DB) {
	if os.Getenv("GRAFT_DB_TRACK") == "" {
		return
	}
	buf := make([]byte, 32<<10)
	openDBs.Store(d, string(buf[:runtime.Stack(buf, false)]))
}

func trackClose(d *DB) { openDBs.Delete(d) }

// OpenDatabases returns, for each database still open, the stack that opened
// it. It is empty unless GRAFT_DB_TRACK is set in the environment.
//
// Internal: a test aid for finding databases left open; not part of the stable API.
func OpenDatabases() map[*DB]string {
	out := map[*DB]string{}
	openDBs.Range(func(k, v any) bool {
		out[k.(*DB)] = v.(string)
		return true
	})
	return out
}
