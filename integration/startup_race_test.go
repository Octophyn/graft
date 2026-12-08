package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/outbox"
)

// Replicas of a first deployment start at the same moment on an empty
// database: every one must start, whoever creates the tables.
func TestOutboxTablesConcurrentStartup(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		cfg := outbox.Config{Relay: false, PollInterval: 50 * time.Millisecond, BatchSize: 100, LeaseTTL: 2 * time.Second, AutoMigrate: true}
		const n = 6
		boxes := make([]*outbox.Outbox, n)
		for i := range boxes {
			o, err := outbox.New(e.open(t, dsn, db.MigrationSet{}), cfg, quiet)
			if err != nil {
				t.Fatal(err)
			}
			boxes[i] = o
		}
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i, o := range boxes {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = o.Start(ctx) }()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("instance %d: %v", i, err)
			}
		}
	})
}
