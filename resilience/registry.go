package resilience

import (
	"context"
	"log/slog"
	"sort"
	"sync"

	"github.com/Octophyn/graft"
)

// Registry owns the named resilience components of an application, so every
// breaker, bulkhead and limiter is on /metrics without further wiring (it is a
// graft.MetricsSource). Asking for a name that exists returns the existing
// component: callers in different packages share one breaker per dependency.
type Registry struct {
	log *slog.Logger

	mu        sync.Mutex
	breakers  map[string]*Breaker
	bulkheads map[string]*Bulkhead
	limiters  map[string]*Limiter
	adaptive  map[string]*AdaptiveLimiter
}

// NewRegistry returns an empty registry. Breaker state changes are logged to log
// (nil uses the default logger).
func NewRegistry(log *slog.Logger) *Registry {
	if log == nil {
		log = slog.Default()
	}
	return &Registry{log: log, breakers: map[string]*Breaker{}, bulkheads: map[string]*Bulkhead{},
		limiters: map[string]*Limiter{}, adaptive: map[string]*AdaptiveLimiter{}}
}

// Breaker returns the breaker called cfg.Name, creating it on first use. cfg is
// ignored when it already exists. Changes of state are logged.
func (r *Registry) Breaker(cfg BreakerConfig) *Breaker {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.breakers[cfg.Name]; b != nil {
		return b
	}
	prev := cfg.OnChange
	cfg.OnChange = func(name string, from, to State) {
		lvl := slog.LevelInfo
		if to == Open {
			lvl = slog.LevelWarn
		}
		r.log.Log(context.Background(), lvl, "circuit breaker changed state", "breaker", name, "from", from, "to", to)
		if prev != nil {
			prev(name, from, to)
		}
	}
	b := NewBreaker(cfg)
	r.breakers[cfg.Name] = b
	return b
}

// Bulkhead returns the bulkhead called cfg.Name, creating it on first use.
func (r *Registry) Bulkhead(cfg BulkheadConfig) *Bulkhead {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.bulkheads[cfg.Name]; b != nil {
		return b
	}
	b := NewBulkhead(cfg)
	r.bulkheads[cfg.Name] = b
	return b
}

// Limiter returns the rate limiter called name, creating it on first use.
func (r *Registry) Limiter(name string, rate float64, burst int) *Limiter {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.limiters[name]; l != nil {
		return l
	}
	l := NewLimiter(name, rate, burst)
	r.limiters[name] = l
	return l
}

// Adaptive returns the adaptive limiter called cfg.Name, creating it on first use.
func (r *Registry) Adaptive(cfg AdaptiveConfig) *AdaptiveLimiter {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.adaptive[cfg.Name]; l != nil {
		return l
	}
	l := NewAdaptiveLimiter(cfg)
	r.adaptive[cfg.Name] = l
	return l
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Metrics implements graft.MetricsSource.
func (r *Registry) Metrics() []graft.MetricSample {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []graft.MetricSample
	g := func(name, help string, kind graft.MetricKind, label string, v float64) {
		out = append(out, graft.MetricSample{Name: name, Help: help, Kind: kind, Labels: map[string]string{"name": label}, Value: v})
	}
	for _, n := range sortedKeys(r.breakers) {
		b := r.breakers[n]
		state := map[State]float64{Closed: 0, HalfOpen: 1, Open: 2}[b.State()]
		g("graft_breaker_state", "Circuit breaker state: 0 closed, 1 half-open, 2 open.", graft.Gauge, n, state)
		g("graft_breaker_rejected_total", "Calls rejected by an open circuit.", graft.Counter, n, float64(b.Rejected()))
		g("graft_breaker_opened_total", "Times the circuit opened.", graft.Counter, n, float64(b.Opened()))
	}
	for _, n := range sortedKeys(r.bulkheads) {
		b := r.bulkheads[n]
		g("graft_bulkhead_in_flight", "Calls holding a bulkhead slot.", graft.Gauge, n, float64(b.InFlight()))
		g("graft_bulkhead_waiting", "Calls queued for a bulkhead slot.", graft.Gauge, n, float64(b.Waiting()))
		g("graft_bulkhead_rejected_total", "Calls rejected because the bulkhead was full.", graft.Counter, n, float64(b.Rejected()))
	}
	for _, n := range sortedKeys(r.limiters) {
		l := r.limiters[n]
		g("graft_ratelimit_allowed_total", "Calls the rate limiter allowed.", graft.Counter, n, float64(l.Allowed()))
		g("graft_ratelimit_rejected_total", "Calls the rate limiter rejected.", graft.Counter, n, float64(l.Rejected()))
	}
	for _, n := range sortedKeys(r.adaptive) {
		l := r.adaptive[n]
		g("graft_concurrency_limit", "Current adaptive concurrency limit.", graft.Gauge, n, float64(l.Limit()))
		g("graft_concurrency_in_flight", "Work admitted by the adaptive limiter.", graft.Gauge, n, float64(l.InFlight()))
		g("graft_concurrency_shed_total", "Work rejected because the limit was reached.", graft.Counter, n, float64(l.Rejected()))
	}
	return out
}
