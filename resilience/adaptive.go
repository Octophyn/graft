package resilience

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Algorithm picks how an AdaptiveLimiter moves its limit.
type Algorithm string

const (
	// Gradient lowers the limit when latency rises above its long-term norm and
	// raises it while latency is steady and the limit is being used. It needs no
	// error signal: queueing shows up as latency first. This is the default.
	Gradient Algorithm = "gradient"
	// AIMD adds one to the limit while calls succeed and multiplies it by
	// Backoff when calls are dropped (timeouts, 429/503/504). Simple and
	// predictable.
	AIMD Algorithm = "aimd"
	// Fixed never changes the limit: a plain concurrency cap.
	Fixed Algorithm = "fixed"
)

// AdaptiveConfig configures an AdaptiveLimiter.
type AdaptiveConfig struct {
	Name      string
	Algorithm Algorithm // default Gradient
	Initial   int       // starting limit (default 20)
	Min       int       // never go below (default 1)
	Max       int       // never go above (default 1000)
	// Window is how many completed calls make one measurement (default 20).
	Window int
	// Tolerance is how much slower than the long-term latency the recent calls
	// may be before Gradient starts to shrink the limit (default 2).
	Tolerance float64
	// Smoothing damps limit changes, 0-1 (default 0.2).
	Smoothing float64
	// Backoff is the AIMD decrease factor on a drop (default 0.9).
	Backoff float64
	// Clock replaces time.Now, for tests.
	Clock func() time.Time
}

// AdaptiveLimiter caps in-flight work with a limit that adapts to how the
// service is coping: when latency rises (a queue is building somewhere) it
// shrinks, so excess work is rejected quickly rather than made to wait in line
// and time out. Acquire it per unit of work and Release the token when done.
type AdaptiveLimiter struct {
	cfg AdaptiveConfig

	mu       sync.Mutex
	limit    float64
	inflight int
	// current measurement window
	n        int
	sumRTT   time.Duration
	maxIn    int
	drops    int
	longRTT  float64 // nanoseconds, exponentially averaged
	rejected atomic.Uint64
	admitted atomic.Uint64
}

// NewAdaptiveLimiter returns a limiter.
func NewAdaptiveLimiter(cfg AdaptiveConfig) *AdaptiveLimiter {
	if cfg.Algorithm == "" {
		cfg.Algorithm = Gradient
	}
	if cfg.Initial <= 0 {
		cfg.Initial = 20
	}
	if cfg.Min <= 0 {
		cfg.Min = 1
	}
	if cfg.Max <= 0 {
		cfg.Max = 1000
	}
	cfg.Max = max(cfg.Max, cfg.Min)
	cfg.Initial = min(max(cfg.Initial, cfg.Min), cfg.Max)
	if cfg.Window <= 0 {
		cfg.Window = 20
	}
	if cfg.Tolerance < 1 {
		cfg.Tolerance = 2
	}
	if cfg.Smoothing <= 0 || cfg.Smoothing > 1 {
		cfg.Smoothing = 0.2
	}
	if cfg.Backoff <= 0 || cfg.Backoff >= 1 {
		cfg.Backoff = 0.9
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &AdaptiveLimiter{cfg: cfg, limit: float64(cfg.Initial)}
}

// Name returns the configured name.
func (l *AdaptiveLimiter) Name() string { return l.cfg.Name }

// Token is one admitted unit of work.
type Token struct {
	l     *AdaptiveLimiter
	start time.Time
	once  sync.Once
}

// Acquire admits a unit of work if the limit allows, else returns false (the
// caller should reject it with ErrOverloaded and a Retry-After hint).
func (l *AdaptiveLimiter) Acquire() (*Token, bool) {
	l.mu.Lock()
	if l.inflight >= int(l.limit) {
		l.mu.Unlock()
		l.rejected.Add(1)
		return nil, false
	}
	l.inflight++
	if l.inflight > l.maxIn {
		l.maxIn = l.inflight
	}
	l.mu.Unlock()
	l.admitted.Add(1)
	return &Token{l: l, start: l.cfg.Clock()}, true
}

// Release ends the unit of work. dropped says the work was shed or timed out
// downstream, which AIMD treats as a congestion signal. Releasing twice is safe.
func (t *Token) Release(dropped bool) {
	t.once.Do(func() { t.l.done(t.l.cfg.Clock().Sub(t.start), dropped) })
}

func (l *AdaptiveLimiter) done(rtt time.Duration, dropped bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inflight--
	if l.cfg.Algorithm == Fixed {
		return
	}
	l.n++
	l.sumRTT += rtt
	if dropped {
		l.drops++
	}
	if l.n < l.cfg.Window {
		return
	}
	short := float64(l.sumRTT) / float64(l.n)
	utilised := l.maxIn*2 >= int(l.limit) // only grow a limit that is actually being used
	drops := l.drops
	l.n, l.sumRTT, l.maxIn, l.drops = 0, 0, l.inflight, 0

	switch l.cfg.Algorithm {
	case AIMD:
		switch {
		case drops > 0:
			l.limit *= l.cfg.Backoff
		case utilised:
			l.limit++
		}
	default: // Gradient
		if l.longRTT == 0 {
			l.longRTT = short
		}
		// the long-term figure follows slowly (about 2000 calls), so a sudden rise stands out for a while
		l.longRTT = l.longRTT*0.98 + short*0.02
		if l.longRTT/short > 2 {
			l.longRTT *= 0.95
		}
		if !utilised && drops == 0 {
			break
		}
		gradient := math.Max(0.5, math.Min(1, l.cfg.Tolerance*l.longRTT/short))
		if drops > 0 {
			gradient = math.Min(gradient, l.cfg.Backoff)
		}
		next := l.limit*gradient + math.Sqrt(l.limit) // sqrt(limit) is the queue we allow to build
		l.limit = l.limit*(1-l.cfg.Smoothing) + next*l.cfg.Smoothing
	}
	l.limit = math.Min(float64(l.cfg.Max), math.Max(float64(l.cfg.Min), l.limit))
}

// Limit is the current concurrency limit.
func (l *AdaptiveLimiter) Limit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int(l.limit)
}

// InFlight is how much work is admitted right now.
func (l *AdaptiveLimiter) InFlight() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight
}

// Rejected and Admitted count decisions.
func (l *AdaptiveLimiter) Rejected() uint64 { return l.rejected.Load() }
func (l *AdaptiveLimiter) Admitted() uint64 { return l.admitted.Load() }
