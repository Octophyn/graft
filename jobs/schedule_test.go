package jobs

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	dbpkg "github.com/Octophyn/graft/db"
)

func utc(s string) time.Time {
	layout := "2006-01-02 15:04"
	if len(s) > len(layout) {
		layout = "2006-01-02 15:04:05"
	}
	t, err := time.Parse(layout, s)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func loc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("no tz database for %s: %v", name, err)
	}
	return l
}

func TestCronNext(t *testing.T) {
	cases := []struct{ spec, after, want string }{
		{"*/15 * * * *", "2026-01-01 10:07", "2026-01-01 10:15"},
		{"*/15 * * * *", "2026-01-01 10:45", "2026-01-01 11:00"},
		{"0 9 * * MON-FRI", "2026-01-02 09:00", "2026-01-05 09:00"}, // Friday 09:00 -> Monday
		{"0 9 * * 1-5", "2026-01-03 12:00", "2026-01-05 09:00"},     // over the weekend
		{"30 2 * * *", "2026-01-01 02:30", "2026-01-02 02:30"},      // strictly after
		{"0 0 1 * *", "2026-01-15 00:00", "2026-02-01 00:00"},
		{"0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00"},   // next leap day
		{"0 0 31 * *", "2026-04-30 12:00", "2026-05-31 00:00"},   // 30-day month is skipped
		{"0 0 13 * FRI", "2026-01-01 00:00", "2026-01-02 00:00"}, // dom and dow both set: either matches
		{"0 0 * * 0", "2026-01-01 00:00", "2026-01-04 00:00"},    // Sunday as 0
		{"0 0 * * 7", "2026-01-01 00:00", "2026-01-04 00:00"},    // ...and as 7
		{"10-20/5 * * * *", "2026-01-01 00:00", "2026-01-01 00:10"},
		{"0,30 8-10 * * *", "2026-01-01 10:30", "2026-01-02 08:00"},
		{"5/20 * * * *", "2026-01-01 00:06", "2026-01-01 00:25"}, // a/n means a, a+n, ... to the maximum
		{"@hourly", "2026-01-01 10:30", "2026-01-01 11:00"},
		{"@daily", "2026-01-01 10:30", "2026-01-02 00:00"},
		{"@weekly", "2026-01-01 00:00", "2026-01-04 00:00"},
		{"@monthly", "2026-01-31 23:59", "2026-02-01 00:00"},
		{"@yearly", "2026-06-01 00:00", "2027-01-01 00:00"},
		{"0 0 * jan,mar *", "2026-01-31 12:00", "2026-03-01 00:00"},
	}
	for _, c := range cases {
		s, err := Cron(c.spec, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.spec, err)
		}
		if got := s.Next(utc(c.after)); !got.Equal(utc(c.want)) {
			t.Errorf("%q after %s: got %s want %s", c.spec, c.after, got.Format("2006-01-02 15:04"), c.want)
		}
	}
}

func TestCronRejectsBadSpecs(t *testing.T) {
	for spec, want := range map[string]string{
		"* * * *":     "5 fields",
		"* * * * * *": "5 fields",
		"60 * * * *":  "minute",
		"* 24 * * *":  "hour",
		"* * 0 * *":   "day-of-month",
		"* * * 13 *":  "month",
		"* * * * 8":   "day-of-week",
		"*/0 * * * *": "step",
		"a * * * *":   "bad value",
		"5-1 * * * *": "outside",
		"* * * foo *": "bad value",
	} {
		if _, err := Cron(spec, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want error containing %q, got %v", spec, want, err)
		}
	}
}

func TestCronTimeZonesAndDST(t *testing.T) {
	ny, kolkata := loc(t, "America/New_York"), loc(t, "Asia/Kolkata")
	s, _ := Cron("0 9 * * *", kolkata)
	if got := s.Next(utc("2026-01-01 00:00")); !got.Equal(utc("2026-01-01 03:30")) {
		t.Errorf("09:00 in Kolkata is 03:30 UTC: %v", got)
	}
	// Spring forward 2026-03-08: 02:30 does not exist in New York, so that day is skipped.
	s, _ = Cron("30 2 * * *", ny)
	if got := s.Next(utc("2026-03-08 06:00")); !got.Equal(utc("2026-03-09 06:30")) {
		t.Errorf("skip the nonexistent 02:30, fire the next day (EDT = UTC-4): %v", got)
	}
	// Fall back 2026-11-01: 01:30 happens twice; it must fire once.
	s, _ = Cron("30 1 * * *", ny)
	first := s.Next(utc("2026-11-01 04:00"))
	if !first.Equal(utc("2026-11-01 05:30")) {
		t.Errorf("first 01:30 (EDT): %v", first)
	}
	if second := s.Next(first); !second.Equal(utc("2026-11-02 06:30")) {
		t.Errorf("must not fire again for the repeated 01:30 (EST) but on the next day: %v", second)
	}
}

func TestEveryIsAlignedAndStrictlyIncreasing(t *testing.T) {
	e := Every(10 * time.Minute)
	got := e.Next(utc("2026-01-01 10:07"))
	if !got.Equal(utc("2026-01-01 10:10")) {
		t.Fatalf("aligned to the epoch so that all instances agree: %v", got)
	}
	if next := e.Next(got); !next.Equal(utc("2026-01-01 10:20")) {
		t.Fatalf("%v", next)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("sub-second intervals are rejected")
		}
	}()
	Every(time.Millisecond)
}

// ---- scheduler

var Tick = Define[string]("tick")

func schedRig(t *testing.T) (*rig, func() *Scheduler) {
	r := newRig(t)
	return r, func() *Scheduler {
		s := NewScheduler(r.q, testCfg(), quiet)
		return s
	}
}

func count(t *testing.T, r *rig, where string) int {
	t.Helper()
	var n int
	if err := r.d.QueryRow(ctx, "SELECT COUNT(*) FROM graft_jobs WHERE "+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func prime(s *Scheduler, now time.Time) []*entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		e.next = e.sched.Next(now)
	}
	return append([]*entry(nil), s.entries...)
}

func TestTwoSchedulersFireATickOnce(t *testing.T) {
	r, mk := schedRig(t)
	a, b := mk(), mk()
	for _, s := range []*Scheduler{a, b} {
		if err := Add(s, "report", Every(time.Minute), Tick, "x"); err != nil {
			t.Fatal(err)
		}
	}
	base := utc("2026-01-01 10:00:30")
	ea, eb := prime(a, base), prime(b, base)
	tickTime := utc("2026-01-01 10:01")
	a.fireDue(ctx, ea, tickTime)
	b.fireDue(ctx, eb, tickTime.Add(5*time.Millisecond)) // the other instance, a moment later
	if n := count(t, r, "name = 'tick'"); n != 1 {
		t.Fatalf("a tick must fire exactly once across instances, got %d jobs", n)
	}
	// the next tick fires again (after the previous job finished)
	_, _ = r.d.Exec(ctx, "UPDATE graft_jobs SET status = 'done', unique_key = NULL")
	a.fireDue(ctx, ea, utc("2026-01-01 10:02"))
	b.fireDue(ctx, eb, utc("2026-01-01 10:02"))
	if n := count(t, r, "name = 'tick'"); n != 2 {
		t.Fatalf("one job per tick: %d", n)
	}
}

func TestOverlapPolicy(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []ScheduleOption
		want int
	}{{"skip while the previous run is queued (default)", nil, 1}, {"AllowOverlap", []ScheduleOption{AllowOverlap()}, 3}} {
		t.Run(c.name, func(t *testing.T) {
			r, mk := schedRig(t)
			s := mk()
			_ = Add(s, "slow", Every(time.Minute), Tick, "x", c.opts...)
			entries := prime(s, utc("2026-01-01 10:00:30"))
			for _, ts := range []string{"2026-01-01 10:01", "2026-01-01 10:02", "2026-01-01 10:03"} {
				s.fireDue(ctx, entries, utc(ts)) // the job never runs: it is still pending at every tick
			}
			if n := count(t, r, "name = 'tick'"); n != c.want {
				t.Fatalf("got %d jobs, want %d", n, c.want)
			}
		})
	}
}

func TestStalledSchedulerSkipsMissedTicksInsteadOfBursting(t *testing.T) {
	r, mk := schedRig(t)
	s := mk()
	_ = Add(s, "p", Every(time.Minute), Tick, "x", AllowOverlap())
	entries := prime(s, utc("2026-01-01 10:00:30"))
	s.fireDue(ctx, entries, utc("2026-01-01 15:00:10")) // process was frozen for five hours
	if n := count(t, r, "name = 'tick'"); n != 1 {
		t.Fatalf("one catch-up firing, not 300: %d", n)
	}
	if !entries[0].next.After(utc("2026-01-01 15:00:10")) {
		t.Fatalf("the next tick must be in the future: %v", entries[0].next)
	}
}

func TestCatchUp(t *testing.T) {
	setup := func(t *testing.T, opts ...ScheduleOption) (*rig, *Scheduler) {
		r, mk := schedRig(t)
		s := mk()
		_ = Add(s, "nightly", Every(time.Hour), Tick, "x", opts...)
		// last ran at 10:00; the app was down until 13:20, missing 11:00, 12:00 and 13:00
		_, _ = r.d.Exec(ctx, "INSERT INTO graft_schedules (name, last_tick) VALUES ('nightly', ?)", utc("2026-01-01 10:00"))
		now := utc("2026-01-01 13:20")
		for _, e := range s.entries {
			if e.catchUp {
				s.catchUp(ctx, e, now)
			}
		}
		return r, s
	}
	r, _ := setup(t, CatchUp())
	if n := count(t, r, "name = 'tick'"); n != 1 {
		t.Fatalf("CatchUp runs the most recent missed tick once: %d", n)
	}
	var last time.Time
	_ = r.d.QueryRow(ctx, "SELECT last_tick FROM graft_schedules WHERE name='nightly'").Scan(&last)
	if !last.Equal(utc("2026-01-01 13:00")) {
		t.Fatalf("recorded tick is the latest missed one: %v", last)
	}
	r, _ = setup(t)
	if n := count(t, r, "name = 'tick'"); n != 0 {
		t.Fatalf("by default missed ticks are skipped: %d", n)
	}
	// a first deploy has no history, so there is nothing to catch up
	r2, mk := schedRig(t)
	s := mk()
	_ = Add(s, "fresh", Every(time.Hour), Tick, "x", CatchUp())
	s.catchUp(ctx, s.entries[0], utc("2026-01-01 13:20"))
	if n := count(t, r2, "name = 'tick'"); n != 0 {
		t.Fatalf("%d", n)
	}
}

func TestCatchUpAll(t *testing.T) {
	r, mk := schedRig(t)
	s := mk()
	if err := Add(s, "hourly", Every(time.Hour), Tick, "x", CatchUpAll(2)); err == nil || !strings.Contains(err.Error(), "AllowOverlap") {
		t.Fatalf("CatchUpAll without AllowOverlap would collapse the ticks: %v", err)
	}
	if err := Add(s, "hourly", Every(time.Hour), Tick, "x", CatchUpAll(0), AllowOverlap()); err == nil {
		t.Fatal("a max under 1 is refused")
	}
	if err := Add(s, "hourly", Every(time.Hour), Tick, "x", CatchUpAll(2), AllowOverlap()); err != nil {
		t.Fatal(err)
	}
	// last ran at 10:00; down until 13:20, missing 11:00, 12:00 and 13:00: the last two replay
	_, _ = r.d.Exec(ctx, "INSERT INTO graft_schedules (name, last_tick) VALUES ('hourly', ?)", utc("2026-01-01 10:00"))
	s.catchUp(ctx, s.entries[0], utc("2026-01-01 13:20"))
	if n := count(t, r, "name = 'tick'"); n != 2 {
		t.Fatalf("CatchUpAll(2) replays the two most recent missed ticks: %d", n)
	}
	var last time.Time
	_ = r.d.QueryRow(ctx, "SELECT last_tick FROM graft_schedules WHERE name='hourly'").Scan(&last)
	if !last.Equal(utc("2026-01-01 13:00")) {
		t.Fatalf("recorded tick: %v", last)
	}
	s.catchUp(ctx, s.entries[0], utc("2026-01-01 13:20"))
	if n := count(t, r, "name = 'tick'"); n != 2 {
		t.Fatalf("a second instance catching up finds nothing left: %d", n)
	}
}

func TestSchedulerRunFiresOnTime(t *testing.T) {
	r, mk := schedRig(t)
	s := mk()
	if err := Add(s, "every-second", Every(time.Second), Tick, "x", AllowOverlap()); err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = s.Run(rctx); close(done) }()
	waitFor(t, "two ticks", func() bool { return count(t, r, "name = 'tick'") >= 2 })
	cancel()
	<-done
}

func TestScheduleValidation(t *testing.T) {
	_, mk := schedRig(t)
	s := mk()
	if err := Add(s, "a", Every(time.Minute), Tick, "x"); err != nil {
		t.Fatal(err)
	}
	if err := Add(s, "a", Every(time.Hour), Tick, "x"); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("schedule names coordinate instances and must be unique: %v", err)
	}
	if err := Add(s, "", Every(time.Hour), Tick, "x"); err == nil {
		t.Fatal("a name is required")
	}
}

// ---- the module, wired through a real application

func TestModuleEndToEnd(t *testing.T) {
	path := t.TempDir() + "/app.db"
	cfg := config.FromMap(map[string]any{
		"database": map[string]any{"driver": "sqlite", "dsn": "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
			"max_open_conns": 8, "max_idle_conns": 8},
		"jobs": map[string]any{"poll_interval": "10ms", "concurrency": 2},
	})
	var q *Queue
	var ran atomic.Int32
	got := make(chan Welcome, 1)
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), graft.Profile("dev"),
		dbpkg.Module(), Module(),
		graft.NewModule("app", graft.Invoke(func(w *Worker, queue *Queue, s *Scheduler) error {
			q = queue
			SendWelcome.Handle(w, func(_ context.Context, m Welcome) error { ran.Add(1); got <- m; return nil })
			return Add(s, "welcome-sweep", Every(time.Hour), SendWelcome, Welcome{Email: "sweep"})
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := SendWelcome.Enqueue(ctx, q, Welcome{UserID: 7})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m.UserID != 7 {
			t.Fatalf("%+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the worker started by the module must process jobs")
	}
	waitFor(t, "done", func() bool { i, _ := q.Get(ctx, id); return i.Status == StateDone })
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := app.Stop(sctx); err != nil {
		t.Fatal(err)
	}
}

func TestConfigValidation(t *testing.T) {
	cfg := config.FromMap(map[string]any{"database": map[string]any{"driver": "sqlite", "dsn": "file:x?mode=memory"},
		"jobs": map[string]any{"concurrency": -1, "visibility_timeout": "10ms", "max_attempts": 0}})
	_, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), dbpkg.Module(), Module())
	for _, want := range []string{"jobs.concurrency", "jobs.visibility_timeout", "jobs.max_attempts"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %s in %v", want, err)
		}
	}
	_ = errors.New
}

func TestScheduledBatchesSkipWhileTheLastOneIsRunning(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []ScheduleOption
		want int
	}{{"skip while the previous batch runs (default)", nil, 1}, {"AllowOverlap", []ScheduleOption{AllowOverlap()}, 3}} {
		t.Run(c.name, func(t *testing.T) {
			r, mk := schedRig(t)
			s := mk()
			build := func() *Batch { return stepJob.AddEach(NewBatch("nightly", Sequential()), steps(2)) }
			if err := AddBatch(s, "nightly", Every(time.Minute), build, c.opts...); err != nil {
				t.Fatal(err)
			}
			if err := AddBatch(s, "nightly", Every(time.Minute), build); err == nil {
				t.Fatal("a duplicate schedule name must be rejected")
			}
			entries := prime(s, utc("2026-01-01 10:00:30"))
			for _, ts := range []string{"2026-01-01 10:01", "2026-01-01 10:02", "2026-01-01 10:03"} {
				s.fireDue(ctx, entries, utc(ts)) // nothing processes the batch, so it is still running
			}
			var n int
			if err := r.d.QueryRow(ctx, "SELECT COUNT(*) FROM graft_batches").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != c.want {
				t.Fatalf("got %d batches, want %d", n, c.want)
			}
		})
	}
}
