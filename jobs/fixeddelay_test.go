package jobs

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestFixedDelay(t *testing.T) {
	r, mk := schedRig(t)
	s := mk()
	clock := utc("2026-01-01 10:00")
	r.q.now = func() time.Time { return clock }
	s.now = r.q.now
	if err := Add(s, "poll", FixedDelay(10*time.Minute), Tick, "x"); err != nil {
		t.Fatal(err)
	}
	e := s.entries[0]
	at := func(ts string) time.Time { clock = utc(ts); return s.fireAfterDelay(ctx, e, clock) }
	runs := func() int { return count(t, r, "name = 'tick'") }
	finish := func(status, ts string) {
		t.Helper()
		if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET status = ?, unique_key = NULL, updated_at = ? WHERE status IN ('pending', 'running')", status, utc(ts)); err != nil {
			t.Fatal(err)
		}
	}

	if next := at("2026-01-01 10:00"); runs() != 1 || !next.Equal(utc("2026-01-01 10:10")) {
		t.Fatalf("the first run is at startup: %d runs, next check %v", runs(), next)
	}
	// Still queued or running: no second run, however long it takes.
	if next := at("2026-01-01 10:30"); runs() != 1 || !next.After(clock) {
		t.Fatalf("a run in progress blocks the next: %d", runs())
	}
	_, _ = r.d.Exec(ctx, "UPDATE graft_jobs SET status = 'running'")
	at("2026-01-01 11:00")
	if runs() != 1 {
		t.Fatal("running blocks too")
	}
	// It finished at 11:05: the next run is due at 11:15, not before.
	finish(StateDone, "2026-01-01 11:05")
	if next := at("2026-01-01 11:10"); runs() != 1 || !next.Equal(utc("2026-01-01 11:15")) {
		t.Fatalf("too early: %d runs, next %v", runs(), next)
	}
	if at("2026-01-01 11:15"); runs() != 2 {
		t.Fatalf("due: %d", runs())
	}
	// A run that went dead counts as finished too.
	finish(StateDead, "2026-01-01 11:20")
	if at("2026-01-01 11:29"); runs() != 2 {
		t.Fatal("dead + 9m: not yet")
	}
	if at("2026-01-01 11:30"); runs() != 3 {
		t.Fatal("dead + 10m: due")
	}

	// A second instance checking at the same moment finds the run in progress.
	other := mk()
	other.now = s.now
	_ = Add(other, "poll", FixedDelay(10*time.Minute), Tick, "x")
	other.fireAfterDelay(ctx, other.entries[0], clock.Add(time.Second))
	if runs() != 3 {
		t.Fatalf("two instances must not both enqueue: %d", runs())
	}
}

func TestFixedDelayOptionsAreChecked(t *testing.T) {
	_, mk := schedRig(t)
	s := mk()
	for _, opts := range [][]ScheduleOption{{CatchUp()}, {AllowOverlap()}, {CatchUpAll(2), AllowOverlap()}} {
		if err := Add(s, "x", FixedDelay(time.Minute), Tick, "x", opts...); err == nil || !strings.Contains(err.Error(), "FixedDelay") {
			t.Errorf("%d options: %v", len(opts), err)
		}
	}
	if err := AddBatch(s, "b", FixedDelay(time.Minute), func() *Batch { return NewBatch("b") }); err == nil {
		t.Fatal("AddBatch refuses FixedDelay")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("under a second panics, as Every does")
		}
	}()
	FixedDelay(time.Millisecond)
}

// End to end with a real worker: runs never overlap, and each starts at least
// the delay after the previous one finished.
func TestFixedDelayWithAWorker(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a few seconds")
	}
	r, mk := schedRig(t)
	s := mk()
	if err := Add(s, "slow", FixedDelay(time.Second), Tick, "x"); err != nil {
		t.Fatal(err)
	}
	type span struct{ start, end time.Time }
	runs := make(chan span, 10)
	w := r.worker(t, nil)
	Tick.Handle(w, func(context.Context, string) error {
		st := time.Now()
		time.Sleep(700 * time.Millisecond)
		runs <- span{st, time.Now()}
		return nil
	})
	start(t, w)
	sctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(sctx) }()
	var got []span
	for len(got) < 3 {
		select {
		case sp := <-runs:
			got = append(got, sp)
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d runs", len(got))
		}
	}
	for i := 1; i < len(got); i++ {
		if gap := got[i].start.Sub(got[i-1].end); gap < time.Second {
			t.Fatalf("run %d started %v after the previous finished (want >= 1s)", i, gap)
		}
	}
}
