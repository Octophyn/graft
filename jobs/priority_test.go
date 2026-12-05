package jobs

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

var urgent = Define[string]("email.urgent", DefaultPriority(5))

// Among due jobs, workers claim higher priorities first, then the earliest due.
func TestPriorityOrdersClaims(t *testing.T) {
	r := newRig(t)
	for _, j := range []struct {
		name string
		opts []EnqueueOption
	}{
		{"low", []EnqueueOption{Priority(-1)}},
		{"plain-1", nil},
		{"high", []EnqueueOption{Priority(10)}},
		{"plain-2", nil},
	} {
		if _, err := SendWelcome.Enqueue(ctx, r.q, Welcome{Email: j.name}, j.opts...); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // distinct run_at, so ties are ordered by time
	}
	if _, err := urgent.Enqueue(ctx, r.q, "by-default"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []string
	w := r.worker(t, func(c *Config) { c.Concurrency = 1 })
	SendWelcome.Handle(w, func(_ context.Context, m Welcome) error {
		mu.Lock()
		order = append(order, m.Email)
		mu.Unlock()
		return nil
	})
	urgent.Handle(w, func(_ context.Context, s string) error { mu.Lock(); order = append(order, s); mu.Unlock(); return nil })
	start(t, w)
	waitFor(t, "all jobs", func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == 5 })
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(order, ","); got != "high,by-default,plain-1,plain-2,low" {
		t.Fatalf("order: %s", got)
	}
}

func TestPriorityIsStoredForBatchMembersAndShown(t *testing.T) {
	r := newRig(t)
	id, err := SendWelcome.Enqueue(ctx, r.q, Welcome{}, Priority(3))
	if err != nil {
		t.Fatal(err)
	}
	if p := r.info(t, id).Priority; p != 3 {
		t.Fatalf("Info.Priority: %d", p)
	}
	b := NewBatch("prio")
	SendWelcome.AddTo(b, Welcome{}, Priority(7))
	urgent.AddTo(b, "x")
	if _, err := b.Enqueue(ctx, r.q); err != nil {
		t.Fatal(err)
	}
	var got []int
	rows, err := r.d.Query(ctx, "SELECT priority FROM graft_jobs WHERE batch_id IS NOT NULL ORDER BY batch_pos")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p int
		_ = rows.Scan(&p)
		got = append(got, p)
	}
	if len(got) != 2 || got[0] != 7 || got[1] != 5 {
		t.Fatalf("batch member priorities: %v", got)
	}
}

func TestOlderJobsTablesGainThePriorityColumn(t *testing.T) {
	d := newDB(t)
	old := strings.Replace(jobsDDL, "	priority     INTEGER      NOT NULL DEFAULT 0,\n", "", 1)
	if old == jobsDDL {
		t.Fatal("test setup: the DDL no longer has a priority column to remove")
	}
	if _, err := d.Exec(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, "INSERT INTO graft_jobs (id, queue, name, payload, status, attempts, max_attempts, run_at, created_at, updated_at) VALUES ('old1', 'default', 'email.welcome', '{}', 'pending', 0, 3, ?, ?, ?)",
		time.Now().UTC(), time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	q, err := NewQueue(d, testCfg(), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Start(ctx); err != nil {
		t.Fatalf("upgrading: %v", err)
	}
	if i, err := q.Get(ctx, "old1"); err != nil || i.Priority != 0 {
		t.Fatalf("a job queued before the upgrade has priority 0: %+v %v", i, err)
	}
	if _, err := SendWelcome.Enqueue(ctx, q, Welcome{}, Priority(2)); err != nil {
		t.Fatalf("the upgraded table accepts priorities: %v", err)
	}
}
