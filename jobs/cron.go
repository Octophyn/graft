package jobs

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule computes when something next fires.
type Schedule interface {
	// Next returns the first fire time strictly after t, or the zero time if
	// there is none.
	Next(t time.Time) time.Time
}

// Every fires on a fixed interval aligned to the Unix epoch, so every instance
// computes the same instants (and the scheduler can fire each exactly once).
// It is a fixed rate: ticks do not wait for the previous run (a tick is
// skipped while it is still queued or running, unless AllowOverlap). For a
// pause between runs, use FixedDelay.
func Every(d time.Duration) Schedule {
	if d < time.Second {
		panic("jobs: Every needs an interval of at least one second")
	}
	return every(d)
}

type every time.Duration

// FixedDelay runs the job d after the previous run finished (succeeded, or
// went dead after its retries), however long that run took: for work that
// must never overlap and should pause between runs, such as polling a slow
// upstream. The first run is at startup if the schedule has no run yet.
//
// Only Add accepts it (not AddBatch), without CatchUp, CatchUpAll or
// AllowOverlap. The previous run is found as the newest job of that job name
// enqueued since the schedule's last fire, so do not also enqueue the job by
// hand.
func FixedDelay(d time.Duration) Schedule {
	if d < time.Second {
		panic("jobs: FixedDelay needs a delay of at least one second")
	}
	return fixedDelay(d)
}

type fixedDelay time.Duration

// Next is the earliest the following run can start: d after t.
func (f fixedDelay) Next(t time.Time) time.Time { return t.Add(time.Duration(f)) }

func (e every) Next(t time.Time) time.Time {
	d := int64(e)
	n := t.UnixNano()
	return time.Unix(0, (n/d+1)*d).UTC()
}

type cronExpr struct {
	minute, hour, dom, month, dow uint64 // bit sets
	domAny, dowAny                bool   // field was "*": decides the day-matching rule
	loc                           *time.Location
	spec                          string // as written, for the API descriptor
}

var cronNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

var cronAliases = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

// Cron parses a standard 5-field cron expression (minute hour day-of-month
// month day-of-week) or an alias (@hourly, @daily, @weekly, @monthly,
// @yearly). Fields accept *, a, a-b, a,b,c, */n and a-b/n; months and weekdays
// accept three-letter names. When both day-of-month and day-of-week are
// restricted, a day matches if either does (classic cron behaviour). loc nil
// means UTC.
func Cron(spec string, loc *time.Location) (Schedule, error) {
	if loc == nil {
		loc = time.UTC
	}
	written := spec
	if a, ok := cronAliases[strings.ToLower(spec)]; ok {
		spec = a
	}
	f := strings.Fields(spec)
	if len(f) != 5 {
		return nil, fmt.Errorf("jobs: cron %q needs 5 fields (minute hour day month weekday), got %d", spec, len(f))
	}
	c := &cronExpr{loc: loc, spec: written}
	var err error
	if c.minute, _, err = parseField(f[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("jobs: cron minute: %w", err)
	}
	if c.hour, _, err = parseField(f[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("jobs: cron hour: %w", err)
	}
	if c.dom, c.domAny, err = parseField(f[2], 1, 31, nil); err != nil {
		return nil, fmt.Errorf("jobs: cron day-of-month: %w", err)
	}
	if c.month, _, err = parseField(f[3], 1, 12, cronNames); err != nil {
		return nil, fmt.Errorf("jobs: cron month: %w", err)
	}
	if c.dow, c.dowAny, err = parseField(f[4], 0, 7, cronNames); err != nil {
		return nil, fmt.Errorf("jobs: cron day-of-week: %w", err)
	}
	if c.dow&(1<<7) != 0 { // 7 is Sunday too
		c.dow |= 1
	}
	return c, nil
}

func parseField(s string, lo, hi int, names map[string]int) (set uint64, star bool, err error) {
	star = s == "*" || s == "?"
	for _, part := range strings.Split(s, ",") {
		rng, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			if step, err = strconv.Atoi(stepStr); err != nil || step < 1 {
				return 0, false, fmt.Errorf("bad step %q", stepStr)
			}
		}
		from, to := lo, hi
		switch {
		case rng == "*" || rng == "?":
			star = star || !hasStep
		case strings.Contains(rng, "-"):
			a, b, _ := strings.Cut(rng, "-")
			if from, err = atoi(a, names); err != nil {
				return 0, false, err
			}
			if to, err = atoi(b, names); err != nil {
				return 0, false, err
			}
		default:
			if from, err = atoi(rng, names); err != nil {
				return 0, false, err
			}
			to = from
			if hasStep { // "a/n" means a through the maximum, every n
				to = hi
			}
		}
		if from < lo || to > hi || from > to {
			return 0, false, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := from; v <= to; v += step {
			set |= 1 << uint(v)
		}
	}
	return set, star, nil
}

func atoi(s string, names map[string]int) (int, error) {
	if v, ok := names[strings.ToLower(s)]; ok {
		return v, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("bad value %q", s)
	}
	return v, nil
}

func (c *cronExpr) dayMatches(t time.Time) bool {
	dom := c.dom&(1<<uint(t.Day())) != 0
	dow := c.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case c.domAny && c.dowAny:
		return true
	case c.domAny:
		return dow
	case c.dowAny:
		return dom
	}
	return dom || dow
}

// Next implements Schedule. It searches field by field, skipping whole months,
// days and hours that cannot match, so it is fast even for yearly schedules.
func (c *cronExpr) Next(after time.Time) time.Time {
	t := after.In(c.loc)
	t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, c.loc).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		switch {
		case c.month&(1<<uint(t.Month())) == 0:
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, c.loc)
		case !c.dayMatches(t):
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, c.loc)
		case c.hour&(1<<uint(t.Hour())) == 0:
			next := time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, c.loc)
			if !next.After(t) { // DST fall-back can repeat an hour: always move forward
				next = t.Add(time.Hour)
			}
			t = next
		case c.minute&(1<<uint(t.Minute())) == 0:
			t = t.Add(time.Minute)
		case repeatedWallTime(t):
			// DST fall-back repeats an hour: fire once, on its first occurrence.
			t = t.Add(time.Minute)
		default:
			return t.UTC()
		}
	}
	return time.Time{}
}

// repeatedWallTime reports whether t shows the same wall-clock minute as one
// hour earlier, i.e. it is the second pass through a repeated hour.
func repeatedWallTime(t time.Time) bool {
	prev := t.Add(-time.Hour)
	return prev.Hour() == t.Hour() && prev.Minute() == t.Minute() && prev.Day() == t.Day() && prev.Month() == t.Month()
}
