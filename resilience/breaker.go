package resilience

import (
	"sync"
	"sync/atomic"
	"time"
)

// State is a circuit breaker's state.
type State string

const (
	Closed   State = "closed"
	Open     State = "open"
	HalfOpen State = "half-open"
)

// BreakerConfig configures a Breaker. Set Failures, Ratio, or both; with
// neither the breaker is disabled and lets everything through.
type BreakerConfig struct {
	Name string
	// Failures opens the circuit after this many consecutive failures.
	Failures int
	// Ratio opens it when at least this fraction (0-1) of the last Window calls
	// failed, once MinCalls calls have been seen. It suits dependencies that
	// fail intermittently rather than all at once.
	Ratio    float64
	Window   int // calls remembered for Ratio (default 20)
	MinCalls int // calls needed before Ratio can trip (default Window/2)
	// Cooldown is how long the circuit stays open before one probe call is let
	// through (default 30s).
	Cooldown time.Duration
	// Clock replaces time.Now, for tests.
	Clock func() time.Time
	// OnChange is told about every state change (logging, alerts). It runs
	// outside the breaker's lock.
	OnChange func(name string, from, to State)
}

// Breaker is a circuit breaker: when a dependency keeps failing it opens and
// rejects calls immediately, so a dead dependency costs nothing and is not
// hammered, then after a cooldown lets a single probe call through. A
// successful probe closes it; a failed probe opens it again.
type Breaker struct {
	cfg BreakerConfig

	mu       sync.Mutex
	failures int // consecutive
	ring     []bool
	ringPos  int
	ringN    int
	ringFail int
	open     bool
	openedAt time.Time
	probing  bool
	gen      uint64 // advances on every open and close; see Permit

	rejected, opened atomic.Uint64
}

// NewBreaker returns a breaker. Breakers hold state, so share one per dependency.
func NewBreaker(cfg BreakerConfig) *Breaker {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 30 * time.Second
	}
	if cfg.Ratio > 0 {
		if cfg.Window <= 0 {
			cfg.Window = 20
		}
		if cfg.MinCalls <= 0 {
			cfg.MinCalls = max(1, cfg.Window/2)
		}
	}
	b := &Breaker{cfg: cfg}
	if cfg.Ratio > 0 {
		b.ring = make([]bool, cfg.Window)
	}
	return b
}

func (b *Breaker) disabled() bool { return b.cfg.Failures <= 0 && b.cfg.Ratio <= 0 }

// Name returns the configured name.
func (b *Breaker) Name() string { return b.cfg.Name }

// Permit is one call the breaker let through. Report its outcome with Record,
// or give it back with Release when the call ended without a verdict (the
// caller cancelled). A permit carries the breaker's generation: a result that
// arrives after the circuit has since opened or closed (a slow call that
// started before the change) is ignored, so it can neither close an open
// circuit nor push back its cooldown. The zero Permit (from a disabled
// breaker) ignores everything.
type Permit struct {
	b     *Breaker
	gen   uint64
	probe bool
}

// Allow reports whether a call may proceed and returns its permit. After the
// cooldown of an open circuit exactly one call gets a probe permit; its
// outcome closes the circuit or opens it again.
func (b *Breaker) Allow() (Permit, bool) {
	if b.disabled() {
		return Permit{}, true
	}
	b.mu.Lock()
	if !b.open {
		p := Permit{b: b, gen: b.gen}
		b.mu.Unlock()
		return p, true
	}
	if b.probing || b.cfg.Clock().Sub(b.openedAt) < b.cfg.Cooldown {
		b.mu.Unlock()
		b.rejected.Add(1)
		return Permit{}, false
	}
	b.probing = true
	p := Permit{b: b, gen: b.gen, probe: true}
	b.mu.Unlock()
	b.changed(Open, HalfOpen)
	return p, true
}

// Record reports the call's outcome.
func (p Permit) Record(success bool) {
	if p.b != nil {
		p.b.record(p, success)
	}
}

// Release gives the permit back without a verdict: neither a success nor a
// failure of the dependency (the caller cancelled).
func (p Permit) Release() {
	b := p.b
	if b == nil || !p.probe {
		return
	}
	b.mu.Lock()
	if p.gen == b.gen {
		b.probing = false
	}
	b.mu.Unlock()
}

func (b *Breaker) record(p Permit, success bool) {
	var from, to State
	b.mu.Lock()
	switch {
	case p.gen != b.gen:
		// The circuit opened or closed since this call started: stale.
	case p.probe:
		b.probing = false
		if success {
			b.open, b.failures = false, 0
			b.resetRing()
			b.gen++
			from, to = HalfOpen, Closed
		} else {
			b.openedAt = b.cfg.Clock()
			b.opened.Add(1)
			from, to = HalfOpen, Open
		}
	case b.open:
		// A permit of the current generation is a probe while open; nothing else.
	case success:
		b.failures = 0
		b.push(true)
		if b.trips() { // the ratio can be reached by the call that makes MinCalls
			b.trip()
			from, to = Closed, Open
		}
	default:
		b.failures++
		b.push(false)
		if b.trips() {
			b.trip()
			from, to = Closed, Open
		}
	}
	b.mu.Unlock()
	if to != "" {
		b.changed(from, to)
	}
}

// trip opens the circuit (with the lock held).
func (b *Breaker) trip() {
	b.open, b.openedAt = true, b.cfg.Clock()
	b.gen++
	b.opened.Add(1)
}

func (b *Breaker) trips() bool {
	if b.cfg.Failures > 0 && b.failures >= b.cfg.Failures {
		return true
	}
	return b.cfg.Ratio > 0 && b.ringN >= b.cfg.MinCalls && float64(b.ringFail)/float64(b.ringN) >= b.cfg.Ratio
}

func (b *Breaker) push(success bool) {
	if b.ring == nil {
		return
	}
	if b.ringN == len(b.ring) && !b.ring[b.ringPos] {
		b.ringFail--
	}
	if b.ringN < len(b.ring) {
		b.ringN++
	}
	b.ring[b.ringPos] = success
	if !success {
		b.ringFail++
	}
	b.ringPos = (b.ringPos + 1) % len(b.ring)
}

func (b *Breaker) resetRing() {
	for i := range b.ring {
		b.ring[i] = false
	}
	b.ringPos, b.ringN, b.ringFail = 0, 0, 0
}

// State returns the current state.
func (b *Breaker) State() State {
	if b.disabled() {
		return Closed
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case !b.open:
		return Closed
	case b.probing || b.cfg.Clock().Sub(b.openedAt) >= b.cfg.Cooldown:
		return HalfOpen
	}
	return Open
}

// Rejected is how many calls the breaker has turned away.
func (b *Breaker) Rejected() uint64 { return b.rejected.Load() }

// Opened is how many times the circuit has opened.
func (b *Breaker) Opened() uint64 { return b.opened.Load() }

func (b *Breaker) changed(from, to State) {
	if b.cfg.OnChange != nil {
		b.cfg.OnChange(b.cfg.Name, from, to)
	}
}

// RetryBudget limits retries to a fraction of traffic so that retrying cannot
// turn a struggling dependency's problem into an outage: every call adds Ratio
// tokens, every retry spends one. A floor of MinPerSec tokens a second lets
// low-traffic callers still retry.
type RetryBudget struct {
	Ratio     float64
	MinPerSec float64
	Clock     func() time.Time // default time.Now

	mu     sync.Mutex
	tokens float64
	last   time.Time
	denied atomic.Uint64
}

const budgetCap = 100

func (b *RetryBudget) now() time.Time {
	if b.Clock != nil {
		return b.Clock()
	}
	return time.Now()
}

// Deposit records one call. A nil budget is unlimited.
func (b *RetryBudget) Deposit() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.refill()
	b.tokens = min(budgetCap, b.tokens+b.Ratio)
	b.mu.Unlock()
}

// Withdraw asks permission for one retry.
func (b *RetryBudget) Withdraw() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill()
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	b.denied.Add(1)
	return false
}

// Denied is how many retries the budget has refused.
func (b *RetryBudget) Denied() uint64 {
	if b == nil {
		return 0
	}
	return b.denied.Load()
}

func (b *RetryBudget) refill() {
	now := b.now()
	if b.last.IsZero() {
		b.last, b.tokens = now, b.MinPerSec // start with the floor so the first retries are allowed
		return
	}
	b.tokens = min(budgetCap, b.tokens+now.Sub(b.last).Seconds()*b.MinPerSec)
	b.last = now
}
