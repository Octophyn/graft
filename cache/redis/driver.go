package redis

import (
	"context"
	"fmt"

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

// DriverWith registers the "redis" driver like Driver, and calls customize
// with each instance's Options (read from its configuration section) before
// connecting. It is the place for what configuration cannot express:
// credentials from a secret manager or a cloud IAM token (Options.Customize
// with a go-redis CredentialsProvider), a custom dialer, or a client of your
// own (Options.Client). in.Instance tells the instances apart; in.Config gives
// access to your own keys.
//
//	redis.DriverWith(func(in cache.OpenInput, o *redis.Options) error {
//	    o.Customize = func(u *goredis.UniversalOptions) { u.CredentialsProviderContext = iamToken }
//	    return nil
//	})
func DriverWith(customize func(in cache.OpenInput, o *Options) error) cache.ModuleOption {
	if customize == nil {
		panic("redis: DriverWith needs a function")
	}
	return cache.WithDriver(driver{customize: customize})
}

type driver struct {
	customize func(cache.OpenInput, *Options) error
}

func (driver) Name() string { return DriverName }

func (d driver) Open(_ context.Context, in cache.OpenInput) (cache.Backend, error) {
	o, err := OptionsFromSection(in.Config, in.Section(DriverName))
	if err != nil {
		return nil, err
	}
	if d.customize != nil {
		if err := d.customize(in, &o); err != nil {
			return nil, fmt.Errorf("%s: %w", in.Section(DriverName), err)
		}
	}
	s, err := New(o)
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
