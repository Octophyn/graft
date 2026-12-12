package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// DefaultInstance is the name of the instance configured by cache.driver.
const DefaultInstance = "default"

// Error modes for cache.on_error.
const (
	FailOpen   = "fail_open"
	FailClosed = "fail_closed"
)

// InstanceConfig is a named backend under "cache.instances.<name>".
type InstanceConfig struct {
	// Driver selects the backend of this named instance (memory, redis, or one
	// registered with cache.Module); its keys go under the same prefix
	// (cache.instances.<name>.redis.addrs).
	Driver string `validate:"required"`
}

// CacheConfig tunes one cache by name under "cache.caches.<name>". Values set
// here win over the options given in code, so operations can retune a cache
// without a rebuild.
type CacheConfig struct {
	// Instance is the backend serving this cache (default: "default").
	Instance string
	// TTL and MaxEntries override the cache's defaults when non-zero.
	TTL        time.Duration `config:"ttl" validate:"min=0s"`
	MaxEntries int           `config:"max_entries" validate:"min=0"`
	// Near, when positive, puts an in-process cache with this TTL in front of a
	// shared backend (a two-level cache). It has no effect on in-process backends.
	Near time.Duration `validate:"min=0s"`
}

// Manager opens the configured backends and hands out typed caches, so any
// module can ask for a cache by name without knowing whether it is served from
// memory, Redis, or a custom backend:
//
//	users, err := cache.Typed[int64, User](mgr, "users", cache.TTL(time.Minute))
//
// It is a lifecycle component: backends are closed when the application stops,
// and it reports their health and metrics to the actuator.
type Manager struct {
	cfg     Config
	raw     *config.Config
	reg     *Registry
	log     *slog.Logger
	drivers map[string]Driver

	mu    sync.Mutex
	inst  map[string]*instance
	names map[string]struct{}
}

type instance struct {
	name, driver string
	b            Backend
	store        Store // b.Store() behind the breaker: what caches use
}

// NewManager builds the manager and opens the default instance, so a missing
// driver or bad credentials in its settings fail startup. Other instances are
// opened when the first cache that uses them is created.
func NewManager(cfg Config, raw *config.Config, reg *Registry, log *slog.Logger, set Drivers) (*Manager, error) {
	drivers, err := set.byName()
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{cfg: cfg, raw: raw, reg: reg, log: log, drivers: drivers,
		inst: map[string]*instance{}, names: map[string]struct{}{}}
	for n, b := range set.instances {
		m.inst[n] = m.newInstance(n, "(code)", b)
	}
	if _, err := m.instance(DefaultInstance); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) instance(name string) (*instance, error) {
	name = strings.ToLower(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if in, ok := m.inst[name]; ok {
		return in, nil
	}
	driver, prefix := m.cfg.Driver, "cache"
	if name != DefaultInstance {
		prefix = "cache.instances." + name
		ic, err := config.Bind[InstanceConfig](m.raw, prefix)
		if err != nil {
			return nil, fmt.Errorf("cache: instance %q is not configured (set %s.driver): %w", name, prefix, err)
		}
		driver = ic.Driver
	}
	d, ok := m.drivers[driver]
	if !ok {
		return nil, fmt.Errorf("cache: instance %q uses driver %q, which is not registered (registered: %s); add cache.WithDriver(...) to cache.Module",
			name, driver, driverNames(m.drivers))
	}
	b, err := d.Open(context.Background(), OpenInput{Instance: name, Prefix: prefix, Config: m.raw, Logger: m.log})
	if err != nil {
		return nil, fmt.Errorf("cache: opening instance %q (driver %q): %w", name, driver, err)
	}
	in := m.newInstance(name, driver, b)
	m.inst[name] = in
	return in, nil
}

// newInstance puts the backend's shared store, if it has one, behind a
// breaker shared by every cache on the instance.
func (m *Manager) newInstance(name, driver string, b Backend) *instance {
	return &instance{name: name, driver: driver, b: b,
		store: guard(b.Store(), name, m.cfg.BreakerFailures, m.cfg.BreakerCooldown, m.log)}
}

// TypedOptions are the per-cache settings that depend on the key and value
// types: how values are encoded for a shared backend, and how keys become text.
type TypedOptions[K comparable, V any] struct {
	// Codec encodes values for a shared backend (default: JSON).
	Codec Codec[V]
	// Key turns a key into text for a shared backend (default: fmt.Sprint).
	Key func(K) string
}

// Typed returns the cache called name, served by the backend that
// configuration selects for it. Each name can be created once per Manager;
// share the returned cache instead of asking again.
func Typed[K comparable, V any](m *Manager, name string, opts ...Option) (Cache[K, V], error) {
	return TypedWith(m, name, TypedOptions[K, V]{}, opts...)
}

// MustTyped is Typed that panics on error, for wiring code that cannot proceed
// without the cache.
func MustTyped[K comparable, V any](m *Manager, name string, opts ...Option) Cache[K, V] {
	c, err := Typed[K, V](m, name, opts...)
	if err != nil {
		panic(err)
	}
	return c
}

// TypedWith is Typed with a codec and/or key function.
func TypedWith[K comparable, V any](m *Manager, name string, to TypedOptions[K, V], opts ...Option) (Cache[K, V], error) {
	if err := m.claim(name); err != nil {
		return nil, err
	}
	c, err := buildTyped(m, name, to, opts)
	if err != nil {
		m.release(name)
		return nil, err
	}
	return c, nil
}

func (m *Manager) claim(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dup := m.names[name]; dup {
		return fmt.Errorf("cache: a cache named %q was already created; create it once and share it", name)
	}
	m.names[name] = struct{}{}
	return nil
}

func (m *Manager) release(name string) {
	m.mu.Lock()
	delete(m.names, name)
	m.mu.Unlock()
}

func buildTyped[K comparable, V any](m *Manager, name string, to TypedOptions[K, V], opts []Option) (Cache[K, V], error) {
	cc, err := config.Bind[CacheConfig](m.raw, "cache.caches."+strings.ToLower(name))
	if err != nil {
		return nil, err
	}
	all := append([]Option{TTL(m.cfg.DefaultTTL), MaxEntries(m.cfg.MaxEntries)}, opts...)
	if cc.TTL > 0 {
		all = append(all, TTL(cc.TTL))
	}
	if cc.MaxEntries > 0 {
		all = append(all, MaxEntries(cc.MaxEntries))
	}
	if !m.cfg.Enabled { // the registry turns Memory into a pass-through
		return NewMemory[K, V](m.reg, name, all...), nil
	}
	instName := cc.Instance
	if instName == "" {
		instName = DefaultInstance
	}
	in, err := m.instance(instName)
	if err != nil {
		return nil, err
	}
	if tp, ok := in.b.(TypedProvider[K, V]); ok {
		c, err := tp.NewCache(name, all...)
		if err != nil {
			return nil, fmt.Errorf("cache %q: %w", name, err)
		}
		if s, ok := c.(interface{ Stats() Stats }); ok {
			m.reg.Track(name, s.Stats)
		}
		return c, nil
	}
	store := in.store
	if store == nil {
		return NewMemory[K, V](m.reg, name, all...), nil
	}

	ropts := []RemoteOption[K]{WithLogger[K](m.log)}
	if to.Key != nil {
		ropts = append(ropts, KeyFunc(to.Key))
	}
	if m.cfg.OnError == FailClosed {
		ropts = append(ropts, Strict[K]())
	}
	var c Cache[K, V]
	if cc.Near > 0 {
		// The Remote must keep the cache's own name: it is the key prefix, shared
		// by every instance of the application. Only the Tiered is tracked under it.
		l2 := NewRemote[K, V](nil, name, store, to.Codec, ropts, all...)
		l1 := NewMemory[K, V](nil, name, append(append([]Option(nil), all...), TTL(cc.Near))...)
		t := NewTiered[K, V](m.reg, name, l1, l2, cc.Near)
		m.reg.register(name+"/near", l1.Stats, l1.sweep)
		m.reg.Track(name+"/shared", l2.Stats)
		c = t
	} else {
		c = NewRemote[K, V](m.reg, name, store, to.Codec, ropts, all...)
	}
	if m.cfg.OnError != FailClosed {
		c = failOpen[K, V]{inner: c, name: name, log: m.log}
	}
	return c, nil
}

// parts returns the backend and its store, which may each provide lifecycle,
// health and metrics, and the breaker (metrics only). Health checks reach the
// store directly, so readiness reflects the backend, not the breaker.
func (in *instance) parts() []any {
	out := []any{in.b}
	if s := in.b.Store(); s != nil && !same(s, in.b) {
		out = append(out, s)
	}
	if g, ok := in.store.(*guarded); ok {
		out = append(out, g)
	}
	return out
}

func same(a, b any) (eq bool) {
	defer func() {
		if recover() != nil { // uncomparable dynamic types
			eq = false
		}
	}()
	return a == b
}

func (m *Manager) opened() []*instance {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*instance, 0, len(m.inst))
	for _, in := range m.inst {
		out = append(out, in)
	}
	return out
}

// Stop closes every backend that holds resources.
func (m *Manager) Stop(context.Context) error {
	var errs []error
	for _, in := range m.opened() {
		for _, p := range in.parts() {
			if c, ok := p.(io.Closer); ok {
				if err := c.Close(); err != nil {
					errs = append(errs, fmt.Errorf("cache instance %q: %w", in.name, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// HealthName implements graft.HealthChecker.
func (m *Manager) HealthName() string { return "cache" }

// HealthCheck implements graft.HealthChecker: every opened backend that can
// report its health must be healthy.
func (m *Manager) HealthCheck(ctx context.Context) error {
	var errs []error
	for _, in := range m.opened() {
		for _, p := range in.parts() {
			if h, ok := p.(graft.HealthChecker); ok {
				if err := h.HealthCheck(ctx); err != nil {
					errs = append(errs, fmt.Errorf("instance %q: %w", in.name, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// Metrics implements graft.MetricsSource: the backends' own metrics, labelled
// with the instance name.
func (m *Manager) Metrics() []graft.MetricSample {
	var out []graft.MetricSample
	for _, in := range m.opened() {
		for _, p := range in.parts() {
			src, ok := p.(graft.MetricsSource)
			if !ok {
				continue
			}
			for _, s := range src.Metrics() {
				labels := make(map[string]string, len(s.Labels)+1)
				for k, v := range s.Labels {
					labels[k] = v
				}
				labels["instance"] = in.name
				s.Labels = labels
				out = append(out, s)
			}
		}
	}
	return out
}
