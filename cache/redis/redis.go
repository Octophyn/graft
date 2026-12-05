// Package redis is a cache.Store backed by Redis. It works with a single
// server, Redis Cluster and Sentinel (selected by the addresses and master name
// you give it), and plugs into cache.NewRemote and cache.NewTiered unchanged.
//
// The store reports its own health to /readyz and its counters to /metrics: it
// implements graft.HealthChecker and graft.MetricsSource, so the actuator finds
// it with no registration.
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Octophyn/graft"
)

// Options configures the store.
type Options struct {
	// Addrs are the server addresses (host:port). One address is a single
	// server, several are a Redis Cluster, and with MasterName they are Sentinels.
	Addrs []string
	// MasterName selects Sentinel mode.
	MasterName string
	Username   string
	Password   string
	// DB is the logical database (not supported by Cluster).
	DB int
	// TLS enables TLS when non-nil.
	TLS *tls.Config
	// KeyPrefix is prepended to every key, so several applications can share one
	// Redis (for example "billing:"). It is invisible to the caller.
	KeyPrefix string
	// PoolSize is the connections per node (default: 10 per CPU).
	PoolSize int
	// DialTimeout, ReadTimeout and WriteTimeout bound each operation's I/O
	// (defaults 5s, 3s, 3s). A cache that hangs is worse than one that misses.
	DialTimeout, ReadTimeout, WriteTimeout time.Duration
	// Customize adjusts the go-redis options before the client is created:
	// a credentials provider (rotating passwords, cloud IAM tokens), a custom
	// dialer, hooks, any go-redis setting the fields above do not cover.
	// Ignored when Client is set.
	Customize func(*goredis.UniversalOptions)
	// Client uses a ready client instead of connecting from the fields above.
	// The store then does not close it.
	Client goredis.UniversalClient

	// creds follows rotation of a password from a secret manager
	// (OptionsFromSection); stopRotation unregisters it.
	creds        *liveCreds
	stopRotation func()
}

// Store implements cache.Store over Redis.
type Store struct {
	c      goredis.UniversalClient
	prefix string
	owns   bool
	stop   func() // unregisters credential rotation

	gets, hits, sets, deletes, errs atomic.Uint64
}

// New connects the store. The connection is lazy: a Redis that is down at
// startup does not stop the application (the cache degrades, readiness reports
// it); use Ping to fail fast instead.
func New(o Options) (*Store, error) {
	if o.Client != nil {
		if o.stopRotation != nil {
			o.stopRotation() // the application's own client has its own credentials
		}
		return &Store{c: o.Client, prefix: o.KeyPrefix}, nil
	}
	if len(o.Addrs) == 0 {
		return nil, errors.New("redis: at least one address is required")
	}
	uo := o.UniversalOptions()
	if o.Customize != nil {
		o.Customize(uo)
	}
	return &Store{c: goredis.NewUniversalClient(uo), prefix: o.KeyPrefix, owns: true, stop: o.stopRotation}, nil
}

// UniversalOptions returns the go-redis options New connects with, to build a
// client of your own from the same settings.
func (o Options) UniversalOptions() *goredis.UniversalOptions {
	uo := &goredis.UniversalOptions{
		Addrs: o.Addrs, MasterName: o.MasterName, Username: o.Username, Password: o.Password,
		DB: o.DB, TLSConfig: o.TLS, PoolSize: o.PoolSize,
		DialTimeout: dflt(o.DialTimeout, 5*time.Second), ReadTimeout: dflt(o.ReadTimeout, 3*time.Second),
		WriteTimeout: dflt(o.WriteTimeout, 3*time.Second),
	}
	if o.creds != nil {
		uo.CredentialsProvider = o.creds.get // a rotated password is used by new connections
	}
	return uo
}

func dflt(v, d time.Duration) time.Duration {
	if v <= 0 {
		return d
	}
	return v
}

// Get implements cache.Store.
func (s *Store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	s.gets.Add(1)
	b, err := s.c.Get(ctx, s.prefix+key).Bytes()
	switch {
	case errors.Is(err, goredis.Nil):
		return nil, false, nil
	case err != nil:
		s.errs.Add(1)
		return nil, false, fmt.Errorf("redis get: %w", err)
	}
	s.hits.Add(1)
	return b, true, nil
}

// Set implements cache.Store. A zero ttl means no expiry.
func (s *Store) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	s.sets.Add(1)
	if ttl < 0 {
		return nil // already expired: a ttl of 0 would mean no expiry
	}
	if err := s.c.Set(ctx, s.prefix+key, value, ttl).Err(); err != nil {
		s.errs.Add(1)
		return fmt.Errorf("redis set: %w", err)
	}
	return nil
}

// Delete implements cache.Store.
func (s *Store) Delete(ctx context.Context, key string) error {
	s.deletes.Add(1)
	if err := s.c.Del(ctx, s.prefix+key).Err(); err != nil {
		s.errs.Add(1)
		return fmt.Errorf("redis delete: %w", err)
	}
	return nil
}

// Ping checks the connection.
func (s *Store) Ping(ctx context.Context) error { return s.c.Ping(ctx).Err() }

// Close releases the connections, if the store created them.
func (s *Store) Close() error {
	if s.stop != nil {
		s.stop()
	}
	if s.owns {
		return s.c.Close()
	}
	return nil
}

// HealthName implements graft.HealthChecker.
func (s *Store) HealthName() string { return "redis" }

// HealthCheck implements graft.HealthChecker.
func (s *Store) HealthCheck(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.Ping(ctx)
}

// Metrics implements graft.MetricsSource.
func (s *Store) Metrics() []graft.MetricSample {
	op := func(name string, v uint64) graft.MetricSample {
		return graft.MetricSample{Name: "graft_redis_operations_total", Help: "Redis cache operations.",
			Kind: graft.Counter, Labels: map[string]string{"op": name}, Value: float64(v)}
	}
	return []graft.MetricSample{
		op("get", s.gets.Load()), op("set", s.sets.Load()), op("delete", s.deletes.Load()),
		{Name: "graft_redis_hits_total", Help: "Redis cache reads that found a value.", Kind: graft.Counter, Value: float64(s.hits.Load())},
		{Name: "graft_redis_errors_total", Help: "Redis operations that failed.", Kind: graft.Counter, Value: float64(s.errs.Load())},
	}
}
