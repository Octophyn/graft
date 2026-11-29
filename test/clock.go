package test

import (
	"sync"
	"time"
)

// Clock is a manually advanced clock for code that takes its time source as a
// parameter (cache.WithClock, your own Clock interface...).
//
//	clk := test.NewClock(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
//	c := cache.NewMemory[string, int](nil, "c", cache.TTL(time.Minute), cache.WithClock(clk.Now))
//	clk.Advance(2 * time.Minute) // the entry is now expired
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// NewClock starts a clock at start (the zero time becomes 2030-01-01 UTC).
func NewClock(start time.Time) *Clock {
	if start.IsZero() {
		start = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return &Clock{now: start}
}

// Now returns the current fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// Set moves the clock to t.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}
