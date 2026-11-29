package cache

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// Config is the "cache" configuration section.
type Config struct {
	// Enabled is a kill switch. When false every in-process cache becomes a
	// pass-through (always a miss, loaders always run), which is the quickest
	// way to rule caching out while debugging stale data.
	Enabled bool `default:"true"`
	// Driver selects the default backend: "memory" (built in) or the name of a
	// registered driver such as "redis". Further backends go under
	// cache.instances.<name>, and per-cache settings under cache.caches.<name>.
	Driver string `default:"memory"`
	// OnError is what a shared backend's failure means to the application:
	// "fail_open" (default) treats it as a cache miss and logs it, so a Redis
	// outage slows the app down instead of taking it down; "fail_closed" returns
	// the error to the caller.
	OnError string `config:"on_error" default:"fail_open" validate:"oneof=fail_open fail_closed"`
	// DefaultTTL and MaxEntries apply to caches that do not set their own.
	DefaultTTL time.Duration `config:"default_ttl" default:"5m" validate:"min=0s"`
	MaxEntries int           `config:"max_entries" default:"10000" validate:"min=1"`
	// BreakerFailures is how many failures in a row make a shared backend
	// (Redis) count as down. While it is down, calls skip it at once instead
	// of each waiting out its timeouts. After BreakerCooldown one call is
	// let through to see whether it answers again. 0 turns the breaker off.
	BreakerFailures int           `config:"breaker_failures" default:"5" validate:"min=0"`
	BreakerCooldown time.Duration `config:"breaker_cooldown" default:"5s" validate:"min=10ms"`
	// SweepInterval is how often expired entries are purged in the background.
	SweepInterval time.Duration `config:"sweep_interval" default:"1m" validate:"min=1s"`
}

// Registry tracks the application's caches: it reports their metrics (the
// actuator discovers it automatically) and sweeps expired entries. It is a
// lifecycle component: the sweeper starts and stops with the application.
type Registry struct {
	cfg Config

	mu     sync.Mutex
	caches map[string]registered

	stop context.CancelFunc
	done chan struct{}
}

type registered struct {
	stats func() Stats
	sweep func()
}

// NewRegistry builds the registry.
func NewRegistry(cfg Config) *Registry { return &Registry{cfg: cfg, caches: map[string]registered{}} }

func (r *Registry) register(name string, stats func() Stats, sweep func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.caches[name]; dup {
		panic(fmt.Sprintf("cache: a cache named %q is already registered", name))
	}
	r.caches[name] = registered{stats, sweep}
}

// Track registers a cache that is not a *Memory (a Remote or Tiered cache)
// so its stats appear in metrics.
func (r *Registry) Track(name string, stats func() Stats) { r.register(name, stats, nil) }

// Stats returns a snapshot per cache name.
func (r *Registry) Stats() map[string]Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]Stats, len(r.caches))
	for n, c := range r.caches {
		out[n] = c.stats()
	}
	return out
}

// Start launches the background sweeper.
func (r *Registry) Start(context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	r.stop, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		t := time.NewTicker(r.cfg.SweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				r.sweep()
			}
		}
	}()
	return nil
}

// Stop stops the sweeper.
func (r *Registry) Stop(context.Context) error {
	if r.stop != nil {
		r.stop()
		<-r.done
	}
	return nil
}

func (r *Registry) sweep() {
	r.mu.Lock()
	fns := make([]func(), 0, len(r.caches))
	for _, c := range r.caches {
		if c.sweep != nil {
			fns = append(fns, c.sweep)
		}
	}
	r.mu.Unlock()
	for _, f := range fns {
		f()
	}
}

// Metrics implements graft.MetricsSource, labelled by cache name.
func (r *Registry) Metrics() []graft.MetricSample {
	stats := r.Stats()
	names := make([]string, 0, len(stats))
	for n := range stats {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []graft.MetricSample
	add := func(name, help string, kind graft.MetricKind, cache string, v float64) {
		out = append(out, graft.MetricSample{Name: name, Help: help, Kind: kind, Labels: map[string]string{"cache": cache}, Value: v})
	}
	for _, n := range names {
		s := stats[n]
		add("cache_hits_total", "Cache lookups that found a value.", graft.Counter, n, float64(s.Hits))
		add("cache_misses_total", "Cache lookups that found nothing.", graft.Counter, n, float64(s.Misses))
		add("cache_loads_total", "Loader invocations (after stampede protection).", graft.Counter, n, float64(s.Loads))
		add("cache_load_errors_total", "Loader invocations that failed.", graft.Counter, n, float64(s.LoadErrors))
		add("cache_evictions_total", "Entries evicted to stay within the size limit.", graft.Counter, n, float64(s.Evictions))
		add("cache_expirations_total", "Entries removed because their TTL passed.", graft.Counter, n, float64(s.Expirations))
		add("cache_store_errors_total", "Remote store failures that were degraded to misses.", graft.Counter, n, float64(s.StoreErrors))
		add("cache_entries", "Entries currently held.", graft.Gauge, n, float64(s.Entries))
	}
	return out
}

// Module provides Config (section "cache"), the *Registry and the *Manager.
// Options register drivers (cache.WithDriver(redis.Driver())) and ready-made
// instances (cache.WithInstance); the built-in "memory" driver is always there.
func Module(opts ...ModuleOption) graft.Module {
	var set Drivers
	for _, o := range opts {
		o(&set)
	}
	return graft.NewModule("cache",
		graft.ProvideConfig[Config]("cache"),
		graft.Supply(set),
		graft.Provide(NewRegistry),
		graft.Provide(NewManager),
	)
}
