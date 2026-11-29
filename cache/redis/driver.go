package redis

import (
	"context"

	"github.com/Octophyn/graft/cache"
)

// DriverName is the value of cache.driver (or cache.instances.<name>.driver)
// that selects this driver.
const DriverName = "redis"

// Driver registers the "redis" cache driver. Its settings come from the
// instance's "redis" section: "cache.redis" for the default instance,
// "cache.instances.<name>.redis" for a named one.
//
//	graft.Run(cache.Module(redis.Driver()))
//
//	cache:
//	  driver: redis
//	  redis:
//	    addrs: [redis-1:6379]
//	    password: ${REDIS_PASSWORD}
func Driver() cache.ModuleOption { return cache.WithDriver(driver{}) }

type driver struct{}

func (driver) Name() string { return DriverName }

func (driver) Open(_ context.Context, in cache.OpenInput) (cache.Backend, error) {
	s, err := FromSection(in.Config, in.Section(DriverName))
	if err != nil {
		return nil, err
	}
	return Backend(s), nil
}

// Backend wraps a ready store as a cache backend, to give credentials in code
// instead of configuration:
//
//	s, _ := redis.New(redis.Options{Addrs: []string{"redis:6379"}})
//	cache.Module(cache.WithInstance("default", redis.Backend(s)))
func Backend(s *Store) cache.Backend { return backend{s} }

type backend struct{ s *Store }

func (b backend) Store() cache.Store { return b.s }
