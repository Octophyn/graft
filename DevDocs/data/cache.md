# Cache

Typed caches with stampede protection, served by the backend configuration selects: in memory, Redis or your own, in one or two tiers. **Pre-1.0.**

`cache.Module()` provides
`*cache.Registry` (shared config, stats on `/metrics`) and `*cache.Manager`,
which hands out typed caches served by the backend that configuration selects
(memory, Redis or your own).

```go
graft.Run(cache.Module(redis.Driver()), OrdersModule())   // redis.Driver() makes "redis" selectable
```

## Choosing the backend by configuration

Ask the manager for a cache by name; business code sees only `Cache[K,V]`:

```go
func NewUsers(m *cache.Manager) (*Users, error) {
	c, err := cache.Typed[int64, User](m, "users", cache.TTL(time.Minute))
	if err != nil {
		return nil, err
	}
	return &Users{c: c}, nil
}
```

`cache.Typed` returns an error for an unknown instance or a name created twice
(`MustTyped` panics instead). `cache.TypedWith` adds a codec (default JSON) and
a key function for shared backends.

```yaml
cache:
  driver: redis             # default instance: memory (built in) | redis | any registered driver
  on_error: fail_open       # fail_open: a backend failure is a logged miss; fail_closed: the error is returned
  breaker_failures: 5       # failures in a row that make a shared backend count as down (0: off)
  breaker_cooldown: 5s      # while down it is skipped; then one call checks whether it answers again
  redis:                    # the driver's own section: cache.<driver>
    addrs: [redis-1:6379]
    password: ${REDIS_PASSWORD}
  instances:                # more named backends, opened on first use
    sessions:
      driver: redis
      redis: { addrs: [sessions:6379] }       # cache.instances.<name>.<driver>
  caches:                   # per cache, by name; config wins over options given in code
    users:    { ttl: 10m, near: 30s }         # near: in-process level in front of the shared backend
    sessions: { instance: sessions, ttl: 30m }
```

- **Drivers:** `memory` is built in; `redis.Driver()` (module `cache/redis`)
  reads `cache.redis` for the default instance and
  `cache.instances.<name>.redis` for named ones.
- **Credentials in code:** `cache.Module(cache.WithInstance("default", redis.Backend(store)))`.
- **Your own backend:** `cache.WithDriver(cache.StoreDriver("memcached", open))`
  where `open` returns a `cache.Store` (Get, Set, Delete with TTL). A backend that
  builds typed caches itself implements `cache.TypedProvider[K,V]`; one that needs
  closing, health or metrics implements `io.Closer`, `graft.HealthChecker`,
  `graft.MetricsSource`, and the manager wires them to shutdown, `/readyz` and
  `/metrics` (metrics get an `instance` label).
- `near` stacks an in-process cache (TTL = the `near` value) over the shared
  backend; the stats appear as `<name>`, `<name>/near` and `<name>/shared`.
  See the staleness note under [Two tiers](#3-two-tiers-tiered).
- `cache.enabled: false` still turns every cache, whatever its backend, into a pass-through.
- `fail_closed` makes `Get`, `Set`, `Delete` **and** `GetOrLoad` return the
  backend's error; `fail_open` (default) makes a backend failure a miss and
  `GetOrLoad` runs the loader.

The constructors below (`NewMemory`, `NewRemote`, `NewTiered`) remain available
for code that builds a cache directly.

## Configuration

```yaml
cache:
  enabled: true        # false turns every in-process cache into a pass-through (always miss): quickest way to rule out stale data
  default_ttl: 5m
  max_entries: 10000
  sweep_interval: 1m
  driver: memory       # default backend; see "Choosing the backend by configuration"
  on_error: fail_open
  breaker_failures: 5  # shared backends only; see "When the backend is down"
  breaker_cooldown: 5s
```

### When the backend is down

A Redis that is down usually fails *slowly*: each call waits out the dial or read timeout
(3 to 5 s by default) before failing. A cache is consulted on every request, so without a
guard every request would pay that wait. Each shared backend instance (all the caches on it)
has a circuit breaker:

- After `breaker_failures` failures in a row (default 5) the backend counts as down. Calls
  skip it at once and return `cache.ErrBackendUnavailable`. With `fail_open` callers never
  see that error: a read is a miss and `GetOrLoad` runs the loader. With `fail_closed` it is
  a retryable 503, `CACHE_UNAVAILABLE`.
- Every `breaker_cooldown` (default 5 s) one call is let through. If it succeeds, the
  backend is back and caching resumes.
- A call that fails because the *caller* gave up (its context was cancelled or timed out)
  does not count.
- The outage is logged twice: once when the backend starts being skipped and once when it
  answers again. You don't get a warning per request. Failed invalidations (`Delete`) are
  still logged each time, because they can leave stale data behind.
- Readiness (`/readyz`) checks Redis itself, not the breaker. Metrics:
  `cache_backend_unavailable{instance}` (1 while skipped), `cache_backend_skipped_total` and
  `cache_backend_trips_total`.

Measured against a real Redis that was stopped: without the breaker every request took 3.5 s.
With it, the first three took 5.2 s together, then 200 requests took 49 ms.

## The interface

Every cache implements the same typed interface, so you can start in-process and
move to Redis without touching callers:

```go
type Cache[K comparable, V any] interface {
	Get(ctx, key) (V, bool, error)
	Set(ctx, key, value, opts ...CallOption) error      // cache.WithTTL(d), cache.WithNoExpiry()
	Delete(ctx, key) error                              // an in-flight load will not store its stale result
	GetOrLoad(ctx, key, load func(ctx) (V, error), opts ...CallOption) (V, error)
}
```

`GetOrLoad` is the one to reach for: concurrent callers for one key **share a
single load**, and load errors are returned to every waiter and never cached.

## Styles

### 1. In-process (`Memory`)

```go
notes := cache.NewMemory[int64, Note](reg, "notes",
	cache.TTL(time.Minute), cache.MaxEntries(1000), cache.Jitter(0.1))

n, err := notes.GetOrLoad(ctx, id, func(ctx context.Context) (Note, error) {
	return repo.FindByID(ctx, id)
})
```

Options: `TTL`, `NoExpiry`, `MaxEntries`, `Jitter(fraction)` (spreads expiry so
keys do not expire together), `Shards`, `LoadTimeout`, `WithClock` (tests).

### 2. Shared (`Remote`) over a `Store`

```go
store := cache.NewMemoryStore()            // in-memory Store, for tests and single instance
// production: graft/cache/redis
store, err := redis.FromConfig(cfg, log)   // reads cache.redis.*

users := cache.NewRemote[string, User](reg, "users", store, cache.JSONCodec[User]{},   // nil also means JSON
	[]cache.RemoteOption[string]{cache.KeyFunc(func(k string) string { return "user:" + k })},
	cache.TTL(10*time.Minute))
```

Redis config (`cache.redis`): `addrs` (several = Cluster; with `master_name` =
Sentinel), `username`, `password` (secret), `db`, `tls`, `key_prefix`,
`pool_size`, `dial_timeout`, `read_timeout`, `write_timeout`. Implement
`cache.Codec[V]` for formats other than JSON.

TLS: `tls: true` verifies the server against the system roots. For a private CA,
mutual TLS or a different name on the certificate, set any of the `tls_*` keys
(each turns TLS on):

```yaml
cache:
  redis:
    addrs: [redis.internal:6380]
    tls_ca_file: /etc/graft/redis-ca.pem      # the CA that signed the server's certificate
    tls_cert_file: /etc/graft/client.pem      # a client certificate (mutual TLS)...
    tls_key_file: /etc/graft/client-key.pem   # ...and its key; the two go together
    tls_server_name: redis.internal           # the name to verify, if not the host dialled
```

A missing or unreadable file fails startup, naming the section.

A `password` from a secret manager (`password: ${awssm://prod/redis#password}`) is
rotated live: new connections use the rotated value, open ones stay authenticated
(see [Secrets](../security/secrets.md)).

Anything configuration cannot express goes in code, on the options read from it:
`redis.DriverWith(func(in cache.OpenInput, o *redis.Options) error { ... })` registers the
driver like `redis.Driver()` and calls the function for each instance. Set `o.Customize` to
adjust the go-redis options (a `CredentialsProviderContext` for rotating passwords or cloud IAM
tokens, a custom `Dialer`, hooks), or `o.Client` to use a client you built yourself
(`o.UniversalOptions()` gives the configured settings to start from). Outside the driver,
`redis.OptionsFromSection` then `redis.New` does the same.

### 3. Two tiers (`Tiered`)

```go
c := cache.NewTiered[string, User](reg, "users", l1Memory, l2Remote, 5*time.Second)
```

Reads try L1 then L2 and promote hits; writes go to both. L1 is per instance, so
another instance's update can be served stale from L1 until its (short) TTL
passes. Keep the L1 TTL short or invalidate through events.

### 4. Per tenant

```go
c := cache.NewTenantMemory[string, Config](reg, "settings")   // keys namespaced by context tenant
c := cache.ForTenants(innerCacheOfTenantKeys)                 // wrap any Cache[TenantKey[K], V]
```

A load is never shared across tenants; a context with no tenant returns
`cache.ErrNoTenant`.

### 5. Wrap a function

`cache.Wrap(fn, c)` returns a function with the same signature that reads
through the cache.

## Invalidate after commit

Invalidate from `db.AfterCommit` so the cache changes only once the write is
durable:

```go
db.Tx(ctx, d, func(ctx context.Context) error {
	if err := notes.Delete(ctx, id); err != nil { return err }
	db.AfterCommit(ctx, func(ctx context.Context) { _ = c.Delete(ctx, id) })
	return nil
})
```

## Metrics

Hits, misses, loads and size per named cache appear on `/metrics`;
`reg.Stats()` returns them in code.
