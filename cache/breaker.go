package cache

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// ErrBackendUnavailable is returned, without calling the backend, while a
// shared cache backend is considered down: it failed cache.breaker_failures
// times in a row and has not answered since. With the default fail_open
// policy callers never see it (a read is a miss, GetOrLoad runs the loader);
// with fail_closed it reaches them as a retryable 503.
var ErrBackendUnavailable = errs.Unavailable("CACHE_UNAVAILABLE", "the cache backend is unavailable")

// guarded puts a circuit breaker in front of a shared Store. A backend that is
// down usually fails slowly (dial and read timeouts of seconds), and a cache
// is consulted on every request: without the breaker each request would wait
// out those timeouts before falling through to the loader. After `failures`
// consecutive failures the store is skipped for `cooldown`; then one call is
// let through as a probe, and its success closes the breaker again.
//
// Failures caused by the caller's own context (cancelled, deadline passed)
// are not the backend's fault and are not counted.
type guarded struct {
	s        Store
	instance string
	failures int
	cooldown time.Duration
	log      *slog.Logger
	now      func() time.Time

	mu        sync.Mutex
	fails     int       // consecutive failures while closed
	openUntil time.Time // zero: closed
	probing   bool      // half-open: one call is testing the backend

	skipped atomic.Uint64 // calls answered without the backend
	opened  atomic.Uint64 // times the breaker opened
}

func guard(s Store, instance string, failures int, cooldown time.Duration, log *slog.Logger) Store {
	if s == nil || failures <= 0 {
		return s
	}
	return &guarded{s: s, instance: instance, failures: failures, cooldown: cooldown, log: log, now: time.Now}
}

// admit reports whether a call may reach the backend, and whether it is the
// half-open probe.
func (g *guarded) admit() (ok, probe bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.openUntil.IsZero() {
		return true, false
	}
	if g.probing || g.now().Before(g.openUntil) {
		g.skipped.Add(1)
		return false, false
	}
	g.probing = true
	return true, true
}

// done records the outcome of an admitted call.
func (g *guarded) done(ctx context.Context, probe bool, err error) {
	if err != nil && ctx.Err() != nil {
		err = nil // the caller gave up: says nothing about the backend
		if probe {
			g.mu.Lock()
			g.probing = false // let the next call probe instead
			g.mu.Unlock()
			return
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if probe {
		g.probing = false
	}
	if err == nil {
		if !g.openUntil.IsZero() {
			g.openUntil = time.Time{}
			g.log.Info("cache backend is answering again", "instance", g.instance)
		}
		g.fails = 0
		return
	}
	if probe {
		g.openUntil = g.now().Add(g.cooldown) // still down: wait another cooldown
		return
	}
	if !g.openUntil.IsZero() {
		return // a call admitted before the breaker opened, failing late
	}
	g.fails++
	if g.fails >= g.failures {
		g.fails = 0
		g.openUntil = g.now().Add(g.cooldown)
		g.opened.Add(1)
		g.log.Warn("cache backend is failing; skipping it until it answers again",
			"instance", g.instance, "failures", g.failures, "retry_every", g.cooldown, "error", err)
	}
}

func (g *guarded) Get(ctx context.Context, key string) ([]byte, bool, error) {
	ok, probe := g.admit()
	if !ok {
		return nil, false, ErrBackendUnavailable
	}
	v, found, err := g.s.Get(ctx, key)
	g.done(ctx, probe, err)
	return v, found, err
}

func (g *guarded) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	ok, probe := g.admit()
	if !ok {
		return ErrBackendUnavailable
	}
	err := g.s.Set(ctx, key, value, ttl)
	g.done(ctx, probe, err)
	return err
}

func (g *guarded) Delete(ctx context.Context, key string) error {
	ok, probe := g.admit()
	if !ok {
		return ErrBackendUnavailable
	}
	err := g.s.Delete(ctx, key)
	g.done(ctx, probe, err)
	return err
}

// Metrics implements graft.MetricsSource (labelled with the instance by the
// Manager).
func (g *guarded) Metrics() []graft.MetricSample {
	g.mu.Lock()
	open := 0.0
	if !g.openUntil.IsZero() {
		open = 1
	}
	g.mu.Unlock()
	return []graft.MetricSample{
		{Name: "cache_backend_unavailable", Help: "1 while the cache backend is being skipped after repeated failures.", Kind: graft.Gauge, Value: open},
		{Name: "cache_backend_skipped_total", Help: "Cache calls answered without the backend because it was failing.", Kind: graft.Counter, Value: float64(g.skipped.Load())},
		{Name: "cache_backend_trips_total", Help: "Times the cache backend was found failing and skipped.", Kind: graft.Counter, Value: float64(g.opened.Load())},
	}
}

// skippedBackend reports whether err only says the backend is being skipped,
// which the breaker has already logged once.
func skippedBackend(err error) bool { return errors.Is(err, ErrBackendUnavailable) }
