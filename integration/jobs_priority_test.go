package integration

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/jobs"
)

// graft_jobs as v0.1.0 created it: no priority column.
const jobsV010 = `CREATE TABLE graft_jobs (
	id VARCHAR(32) PRIMARY KEY, queue VARCHAR(64) NOT NULL, name VARCHAR(128) NOT NULL, payload {text} NOT NULL,
	status VARCHAR(16) NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL,
	run_at {ts} NOT NULL, locked_by VARCHAR(64), locked_until {ts}, last_error {text},
	unique_key VARCHAR(255) UNIQUE, request_id VARCHAR(64), tenant VARCHAR(64), meta {text},
	batch_id VARCHAR(32), batch_pos INTEGER, created_at {ts} NOT NULL, updated_at {ts} NOT NULL)`

var prioJob = jobs.Define[string]("it.prio")

// Instances of a new version starting together on a v0.1.0 table: every one
// starts (the column is added once), old jobs get priority 0, and workers
// claim by priority.
func TestJobsPriorityUpgradeOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		d := e.open(t, dsn, db.MigrationSet{})
		text, ts := "TEXT", "TIMESTAMP"
		if e.name == "mysql" {
			text, ts = "LONGTEXT", "DATETIME(6)"
		}
		if _, err := d.Exec(ctx, strings.NewReplacer("{text}", text, "{ts}", ts).Replace(jobsV010)); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Add(-time.Minute)
		if _, err := d.Exec(ctx, "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, created_at, updated_at) VALUES ('old', 'default', 'it.prio', '\"old\"', 'pending', 0, 3, "+
			d.Dialect().Placeholder(1)+", "+d.Dialect().Placeholder(2)+", "+d.Dialect().Placeholder(3)+")", now, now, now); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		queues := make([]*jobs.Queue, 4)
		errs := make([]error, 4)
		for i := range queues {
			q, err := jobs.NewQueue(e.open(t, dsn, db.MigrationSet{}), jobCfg(), quiet)
			if err != nil {
				t.Fatal(err)
			}
			queues[i] = q
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = q.Start(ctx) }()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("instance %d failed to start on the upgrade: %v", i, err)
			}
		}
		q := queues[0]
		if i, err := q.Get(ctx, "old"); err != nil || i.Priority != 0 {
			t.Fatalf("old job: %+v %v", i, err)
		}
		for _, j := range []struct {
			v string
			p int
		}{{"low", -5}, {"high", 9}, {"mid", 1}} {
			if _, err := prioJob.Enqueue(ctx, q, j.v, jobs.Priority(j.p)); err != nil {
				t.Fatal(err)
			}
		}
		var mu sync.Mutex
		var order []string
		cfg := jobCfg()
		cfg.Concurrency = 1
		runWorker(t, q, cfg, func(w *jobs.Worker) {
			prioJob.Handle(w, func(_ context.Context, s string) error { mu.Lock(); order = append(order, s); mu.Unlock(); return nil })
		})
		eventually(t, "all jobs", 10*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == 4 })
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(order, ","); got != "high,mid,old,low" {
			t.Fatalf("claim order: %s", got)
		}
	})
}
