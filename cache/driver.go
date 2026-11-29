package cache

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/Octophyn/graft/config"
)

// Backend is one opened cache backend: what a Driver produces for a named
// instance. The Manager builds typed caches on top of it.
//
// A backend that holds values in-process returns a nil Store. A backend over
// a shared service (Redis, Memcached, ...) returns the byte-level Store; the
// Manager adds the codec, stampede protection, TTL jitter, tiering, metrics
// and error policy on top.
//
// A backend may also implement io.Closer (closed when the application
// stops), graft.HealthChecker and graft.MetricsSource (reported through the
// Manager), and TypedProvider for the value types it serves natively.
type Backend interface {
	// Store returns the shared byte store, or nil for an in-process backend.
	Store() Store
}

// TypedProvider is the escape hatch for a backend that builds typed caches
// itself instead of going through a Store. The Manager prefers it over the
// Store when the backend implements it for the requested key and value types.
type TypedProvider[K comparable, V any] interface {
	NewCache(name string, opts ...Option) (Cache[K, V], error)
}

// OpenInput is what a Driver receives when its instance is opened.
type OpenInput struct {
	// Instance is the instance name ("default" or a name under cache.instances).
	Instance string
	// Prefix is the configuration prefix of the instance: "cache" for the
	// default instance, "cache.instances.<name>" for the others. A driver reads
	// its own settings from Section(driverName).
	Prefix string
	// Config is the application configuration, for binding the driver's section.
	Config *config.Config
	Logger *slog.Logger
}

// Section returns the configuration section for a driver's settings, e.g.
// "cache.redis" for the default instance.
func (in OpenInput) Section(driver string) string { return in.Prefix + "." + driver }

// Driver opens backends. Register one with WithDriver; select it with
// cache.driver (default instance) or cache.instances.<name>.driver.
type Driver interface {
	// Name is the value used in configuration ("memory", "redis", ...).
	Name() string
	Open(ctx context.Context, in OpenInput) (Backend, error)
}

// StoreDriver adapts a byte Store to a Driver, which is all a custom
// shared-cache integration needs: three methods (Get, Set, Delete).
//
//	cache.Module(cache.WithDriver(cache.StoreDriver("memcached",
//	    func(ctx context.Context, in cache.OpenInput) (cache.Store, error) { ... })))
func StoreDriver(name string, open func(ctx context.Context, in OpenInput) (Store, error)) Driver {
	return storeDriver{name: name, open: open}
}

type storeDriver struct {
	name string
	open func(ctx context.Context, in OpenInput) (Store, error)
}

func (d storeDriver) Name() string { return d.name }
func (d storeDriver) Open(ctx context.Context, in OpenInput) (Backend, error) {
	s, err := d.open(ctx, in)
	if err != nil {
		return nil, err
	}
	return StoreBackend(s), nil
}

// StoreBackend wraps a ready Store as a Backend, for WithInstance.
func StoreBackend(s Store) Backend { return storeBackend{s} }

type storeBackend struct{ s Store }

func (b storeBackend) Store() Store { return b.s }

// MemoryDriverName is the name of the built-in in-process driver.
const MemoryDriverName = "memory"

type memoryDriver struct{}

func (memoryDriver) Name() string { return MemoryDriverName }
func (memoryDriver) Open(context.Context, OpenInput) (Backend, error) {
	return localBackend{}, nil
}

type localBackend struct{}

func (localBackend) Store() Store { return nil }

// ModuleOption customises Module.
type ModuleOption func(*Drivers)

// Drivers is the set of drivers and ready-made instances a Module registers.
// It is injected into the Manager; build it with Module options.
type Drivers struct {
	drivers   []Driver
	instances map[string]Backend
}

// WithDriver registers a driver, making its name valid in configuration.
// The built-in "memory" driver is always available.
func WithDriver(d Driver) ModuleOption {
	return func(s *Drivers) { s.drivers = append(s.drivers, d) }
}

// WithInstance supplies a ready backend for an instance, so credentials can
// be given in code instead of configuration. It takes precedence over any
// configuration of the same instance name.
//
//	cache.Module(cache.WithInstance("default", cache.StoreBackend(myStore)))
func WithInstance(name string, b Backend) ModuleOption {
	return func(s *Drivers) {
		if s.instances == nil {
			s.instances = map[string]Backend{}
		}
		s.instances[strings.ToLower(name)] = b
	}
}

func (s Drivers) byName() (map[string]Driver, error) {
	m := map[string]Driver{MemoryDriverName: memoryDriver{}}
	for _, d := range s.drivers {
		if d == nil || d.Name() == "" {
			return nil, fmt.Errorf("cache: a driver with an empty name was registered")
		}
		if _, dup := m[d.Name()]; dup {
			return nil, fmt.Errorf("cache: driver %q is registered twice", d.Name())
		}
		m[d.Name()] = d
	}
	return m, nil
}

func driverNames(m map[string]Driver) string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
