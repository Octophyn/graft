package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// Scheduler fires jobs on cron or interval schedules.
//
// It is safe, and intended, to run on every instance. Each tick is claimed in
// the database (graft_schedules) by whichever instance gets there first, in
// the same transaction that enqueues the job, so a tick fires exactly once
// cluster-wide with no leader election. The job then runs on whichever worker
// picks it up.
type Scheduler struct {
	q   *Queue
	cfg Config
	log *slog.Logger
	now func() time.Time

	mu      sync.Mutex
	entries []*entry
}

type entry struct {
	name    string
	sched   Schedule
	enqueue func(ctx context.Context, unique string) error
	catchUp bool
	all     int // CatchUpAll: replay up to this many missed ticks
	overlap bool
	next    time.Time
	jobName string        // Add: the job, to find a FixedDelay schedule's last run
	delay   time.Duration // FixedDelay; 0 for a fixed-rate schedule
}

// NewScheduler builds the scheduler.
func NewScheduler(q *Queue, cfg Config, log *slog.Logger) *Scheduler {
	return &Scheduler{q: q, cfg: cfg, log: log.With("component", "scheduler"), now: func() time.Time { return time.Now().UTC() }}
}

// ScheduleOption customises a schedule.
type ScheduleOption func(*entry)

// CatchUp makes the scheduler run the most recent missed tick once when the
// application starts after having been down across one or more ticks. The
// default is to skip missed ticks.
func CatchUp() ScheduleOption { return func(e *entry) { e.catchUp = true } }

// CatchUpAll makes the scheduler replay every tick missed while the
// application was down, oldest first, up to max of the most recent ones (for
// schedules where each tick stands for a period of work, such as an hourly
// export). It needs AllowOverlap: otherwise a replayed tick is skipped while
// the one before it is still queued. Without CatchUp or CatchUpAll, missed
// ticks are skipped.
func CatchUpAll(max int) ScheduleOption {
	if max < 1 {
		max = -1 // refused by Add (0 means "not set")
	}
	return func(e *entry) { e.catchUp, e.all = true, max }
}

// AllowOverlap lets a new tick enqueue even if the previous run has not
// finished. The default skips a tick while the last one is still queued or
// running.
func AllowOverlap() ScheduleOption { return func(e *entry) { e.overlap = true } }

// Add schedules job with payload under a stable name (used to coordinate
// instances, so do not reuse it for another schedule). It returns an error
// for a duplicate name.
func Add[T any](s *Scheduler, name string, sched Schedule, job Job[T], payload T, opts ...ScheduleOption) error {
	if name == "" {
		return errors.New("jobs: a schedule needs a name")
	}
	e := &entry{name: name, sched: sched, jobName: job.Name()}
	if fd, ok := sched.(fixedDelay); ok {
		e.delay = time.Duration(fd)
	}
	for _, o := range opts {
		o(e)
	}
	if err := e.check(); err != nil {
		return err
	}
	e.enqueue = func(ctx context.Context, unique string) error {
		_, err := job.Enqueue(ctx, s.q, payload, Unique(unique))
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.entries {
		if x.name == name {
			return fmt.Errorf("jobs: schedule %q is already registered", name)
		}
	}
	s.entries = append(s.entries, e)
	return nil
}

// AddBatch schedules a batch: on each tick build returns a fresh batch, which
// is enqueued atomically with the tick claim. Like Add, a tick is skipped
// while the previous batch is still running (unless AllowOverlap), because the
// batch key is held until the batch finishes.
func AddBatch(s *Scheduler, name string, sched Schedule, build func() *Batch, opts ...ScheduleOption) error {
	if name == "" {
		return errors.New("jobs: a schedule needs a name")
	}
	if build == nil {
		return errors.New("jobs: AddBatch needs a build function")
	}
	if _, ok := sched.(fixedDelay); ok {
		return fmt.Errorf("jobs: schedule %q: FixedDelay is for Add, not AddBatch", name)
	}
	e := &entry{name: name, sched: sched}
	for _, o := range opts {
		o(e)
	}
	if err := e.check(); err != nil {
		return err
	}
	e.enqueue = func(ctx context.Context, unique string) error {
		_, err := build().Enqueue(ctx, s.q, BatchKey(unique))
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.entries {
		if x.name == name {
			return fmt.Errorf("jobs: schedule %q is already registered", name)
		}
	}
	s.entries = append(s.entries, e)
	return nil
}

func (e *entry) check() error {
	if e.delay > 0 && (e.catchUp || e.overlap) {
		return fmt.Errorf("jobs: schedule %q: FixedDelay waits for the previous run, so CatchUp, CatchUpAll and AllowOverlap do not apply", e.name)
	}
	if e.all != 0 && (e.all < 1 || !e.overlap) {
		return fmt.Errorf("jobs: schedule %q: CatchUpAll needs a max of at least 1 and AllowOverlap", e.name)
	}
	return nil
}

// Run is the scheduling loop.
func (s *Scheduler) Run(ctx context.Context) error {
	ctx = graft.Untraced(ctx)
	if !s.cfg.Scheduler {
		<-ctx.Done()
		return nil
	}
	s.mu.Lock()
	entries := append([]*entry(nil), s.entries...)
	s.mu.Unlock()
	if len(entries) == 0 {
		<-ctx.Done()
		return nil
	}
	now := s.now()
	for _, e := range entries {
		if e.catchUp {
			s.catchUp(ctx, e, now)
		}
		e.next = e.sched.Next(now)
		if e.delay > 0 {
			e.next = now // checked at once: a first run, or one due since before startup
		}
	}
	s.log.Info("scheduler started", "schedules", len(entries))
	for ctx.Err() == nil {
		next := time.Time{}
		for _, e := range entries {
			if !e.next.IsZero() && (next.IsZero() || e.next.Before(next)) {
				next = e.next
			}
		}
		if next.IsZero() {
			<-ctx.Done()
			return nil
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		s.fireDue(ctx, entries, s.now())
	}
	return nil
}

// fireDue fires every entry whose next time has arrived and schedules its
// following tick. Ticks missed while the process was stalled are skipped, not
// replayed in a burst.
func (s *Scheduler) fireDue(ctx context.Context, entries []*entry, now time.Time) {
	for _, e := range entries {
		if e.next.IsZero() || e.next.After(now) {
			continue
		}
		if e.delay > 0 {
			e.next = s.fireAfterDelay(ctx, e, now)
			continue
		}
		tick := e.next
		s.fire(ctx, e, tick)
		e.next = e.sched.Next(maxTime(tick, now.Add(-time.Nanosecond)))
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// fire claims the tick and enqueues the job atomically.
func (s *Scheduler) fire(ctx context.Context, e *entry, tick time.Time) {
	unique := "sched:" + e.name
	if e.overlap {
		unique += ":" + strconv.FormatInt(tick.Unix(), 10)
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout(s.cfg))
	defer cancel()
	var claimed bool
	var opts []db.TxOption
	if s.q.mysql {
		opts = s.q.txOpts() // a deadlock between instances claiming the same tick is retried
	}
	err := s.q.d.Tx(ctx, func(ctx context.Context) error {
		claimed = false // a retried attempt starts over
		ok, err := s.claimTick(ctx, e.name, tick)
		if err != nil || !ok {
			return err
		}
		claimed = true
		if err := e.enqueue(ctx, unique); err != nil && !errors.Is(err, ErrDuplicate) {
			return err
		}
		return nil
	}, opts...)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			s.log.Error("scheduled tick failed", "schedule", e.name, "tick", tick, "error", err)
		}
	case claimed:
		s.log.Debug("scheduled job enqueued", "schedule", e.name, "tick", tick)
	}
}

// errNotDue rolls back a FixedDelay claim whose previous run is not over (or
// over too recently).
var errNotDue = errors.New("not due")

// fireAfterDelay enqueues a FixedDelay schedule's next run if the previous
// one finished at least e.delay ago, and returns when to look again. The
// claim, the check and the enqueue are one transaction: an instance that
// loses the race blocks on the schedule's row, then sees the new run and
// rolls back.
func (s *Scheduler) fireAfterDelay(ctx context.Context, e *entry, now time.Time) time.Time {
	recheck := now.Add(min(max(e.delay/10, time.Second), 30*time.Second))
	next := recheck
	ctx, cancel := context.WithTimeout(ctx, opTimeout(s.cfg))
	defer cancel()
	var opts []db.TxOption
	if s.q.mysql {
		opts = s.q.txOpts()
	}
	q := s.q
	err := q.d.Tx(ctx, func(ctx context.Context) error {
		next = recheck
		type tickRow struct{ LastTick time.Time }
		prev, err := db.QueryOne[tickRow](ctx, q.d, "SELECT last_tick FROM graft_schedules WHERE name = "+q.ph(1), e.name)
		first := errors.Is(err, db.ErrNotFound)
		if err != nil && !first {
			return err
		}
		ok, err := s.claimTick(ctx, e.name, now)
		if err != nil || !ok {
			return err
		}
		if !first {
			type runRow struct {
				Status    string
				UpdatedAt time.Time
			}
			last, err := db.QueryOne[runRow](ctx, q.d, "SELECT status, updated_at FROM graft_jobs WHERE name = "+q.ph(1)+
				" AND created_at >= "+q.ph(2)+" ORDER BY created_at DESC LIMIT 1", e.jobName, prev.LastTick)
			switch {
			case errors.Is(err, db.ErrNotFound):
				// cleaned up after its retention, or never stored: long finished
			case err != nil:
				return err
			case last.Status == StatePending || last.Status == StateRunning || last.Status == StateWaiting:
				return errNotDue
			case last.UpdatedAt.Add(e.delay).After(now):
				next = last.UpdatedAt.Add(e.delay)
				return errNotDue
			}
		}
		if err := e.enqueue(ctx, "sched:"+e.name); err != nil && !errors.Is(err, ErrDuplicate) {
			return err
		}
		next = now.Add(e.delay) // the earliest the run after this one can start
		s.log.Debug("scheduled job enqueued", "schedule", e.name, "after_delay", e.delay)
		return nil
	}, opts...)
	if err != nil && !errors.Is(err, errNotDue) && ctx.Err() == nil {
		s.log.Error("scheduled run failed", "schedule", e.name, "error", err)
	}
	return next
}

// claimTick atomically advances the schedule's last tick. Exactly one caller
// per tick sees true: the first writer moves last_tick forward, later ones find
// it already at or beyond that tick.
func (s *Scheduler) claimTick(ctx context.Context, name string, tick time.Time) (bool, error) {
	q := s.q
	if q.mysql {
		return s.claimTickMySQL(ctx, name, tick.UTC())
	}
	res, err := q.d.Exec(ctx, "INSERT INTO graft_schedules (name, last_tick) VALUES ("+q.ph(1)+", "+q.ph(2)+") "+
		"ON CONFLICT (name) DO UPDATE SET last_tick = excluded.last_tick WHERE graft_schedules.last_tick < excluded.last_tick", name, tick.UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// claimTickMySQL is claimTick without ON CONFLICT. The conditional update
// comes first: it takes the row's exclusive lock directly, so instances racing
// for a tick queue up behind each other instead of deadlocking, as an insert
// that hits a duplicate (a shared lock, then an upgrade) would. Only a
// schedule's very first tick inserts the row. The update matches exactly the
// rows it changes, so its count means the same whatever the driver's
// clientFoundRows setting.
func (s *Scheduler) claimTickMySQL(ctx context.Context, name string, tick time.Time) (bool, error) {
	q := s.q
	res, err := q.d.Exec(ctx, "UPDATE graft_schedules SET last_tick = "+q.ph(1)+" WHERE name = "+q.ph(2)+" AND last_tick < "+q.ph(3), tick, name, tick)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	_, err = q.d.Exec(ctx, "INSERT INTO graft_schedules (name, last_tick) VALUES ("+q.ph(1)+", "+q.ph(2)+")", name, tick)
	switch {
	case err == nil:
		return true, nil
	case strings.Contains(err.Error(), "Error 1062"):
		return false, nil // the row exists, at or past this tick: another instance has it
	}
	return false, err
}

// catchUp fires the latest missed tick once (CatchUp), or up to e.all of the
// most recent missed ticks in order (CatchUpAll), if the schedule has run
// before and at least one tick has passed since.
func (s *Scheduler) catchUp(ctx context.Context, e *entry, now time.Time) {
	type row struct{ LastTick time.Time }
	qctx, cancel := context.WithTimeout(ctx, opTimeout(s.cfg))
	defer cancel()
	r, err := db.QueryOne[row](qctx, s.q.d, "SELECT last_tick FROM graft_schedules WHERE name = "+s.q.ph(1), e.name)
	if err != nil {
		return // never ran (or unreadable): there is nothing to catch up on
	}
	keep := max(e.all, 1)
	var missed []time.Time // the most recent keep ticks, oldest first
	for t := e.sched.Next(r.LastTick); !t.IsZero() && !t.After(now); t = e.sched.Next(t) {
		if missed = append(missed, t); len(missed) > keep {
			missed = missed[1:]
		}
	}
	if len(missed) > 1 {
		s.log.Info("catching up missed schedule ticks", "schedule", e.name, "ticks", len(missed), "from", missed[0], "to", missed[len(missed)-1])
	} else if len(missed) == 1 {
		s.log.Info("catching up a missed schedule tick", "schedule", e.name, "tick", missed[0])
	}
	for _, t := range missed {
		s.fire(ctx, e, t)
	}
}
