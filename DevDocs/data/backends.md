# Choosing backends by configuration

Cache, database and messaging backends are pluggable: application code depends on an interface, and configuration says which implementation serves it.

The same build runs on in-memory backends on a
laptop and on Redis, Postgres and Kafka in production.

Pre-1.0 for `cache` and `messaging`; the `db` additions are part of the v1 API
(additive only).

## The pattern

| Concept | Cache | Database | Messaging |
|---|---|---|---|
| What business code uses | `cache.Cache[K,V]` | `*db.DB` | `messaging.Broker`, `Topic[T]` |
| Registry you inject | `*cache.Manager` | `*db.Datasources` | `*messaging.Brokers` |
| Default implementation | `cache.driver: memory` | `database.driver` (a `database/sql` driver) | `messaging.driver: memory` |
| Built-in alternatives | `redis` (module `cache/redis`) | postgres, mysql, sqlite dialects | `kafka`, `nats` (modules) |
| More than one | `cache.instances.<name>` | `database.datasources.<name>` | `messaging.brokers.<name>` |
| Your own | `cache.WithDriver(cache.StoreDriver(...))` | `db.WithDialect(driver, dialect)` + the driver import | `messaging.WithDriver(messaging.BrokerDriver(...))` |

Three rules hold everywhere:

1. **Drivers are registered explicitly in `main`**, never by a blank import:
   `cache.Module(redis.Driver())`. Selecting a driver in config that was not
   registered fails startup and lists the registered ones.
2. **Config picks, code lists.** `main` says which implementations *can* be
   used (they are linked into the binary); configuration says which one *is*
   used. Importing a driver does nothing until config selects it.
3. **Credentials come from config or code.** Config layers (file, `.env`,
   environment, flags) apply as usual, secrets are masked in `/_graft/config`
   and errors. In code, pass a ready backend (`cache.WithInstance`,
   `messaging.WithNamedBroker`) instead.

## A complete example

```go
func main() {
	graft.Run(
		graft.Name("shop"),
		db.Module(db.WithDatasource("reporting")),
		cache.Module(redis.Driver()),
		messaging.Module(kafka.Driver(), nats.Driver()),
		web.Module(),
		ShopModule(),
	)
}
```

`config.yaml` (development: everything in-process or a local file):

```yaml
database: { driver: sqlite, dsn: "file:shop.db", datasources: { reporting: { driver: sqlite, dsn: "file:reporting.db" } } }
cache:     { driver: memory }
messaging: { driver: memory }
```

`config-prod.yaml` (production: shared services; secrets come from the environment):

```yaml
database:
  driver: pgx
  datasources:
    reporting: { driver: pgx }          # SHOP_DATABASE_DATASOURCES_REPORTING_DSN from the environment
cache:
  driver: redis
  redis: { addrs: [redis-1:6379], key_prefix: "shop:" }      # SHOP_CACHE_REDIS_PASSWORD
  caches:
    products: { ttl: 10m, near: 30s }    # in-process level in front of Redis
messaging:
  driver: kafka
  kafka: { brokers: [kafka-1:9092, kafka-2:9092] }
  brokers:
    notifications: { driver: nats, nats: { url: "nats://nats:4222" } }
```

Business code is identical in both profiles:

```go
func NewCatalog(m *cache.Manager, ds *db.Datasources) (*Catalog, error) {
	products, err := cache.Typed[string, Product](m, "products", cache.TTL(time.Minute))
	if err != nil {
		return nil, err
	}
	reporting, err := ds.Get("reporting")
	...
}
```

## Cache

Full reference: [Cache](cache.md#choosing-the-backend-by-configuration).

- `cache.driver` chooses the default instance; `cache.instances.<name>.driver` adds
  others (opened on first use); `cache.caches.<name>` sets `instance`, `ttl`,
  `max_entries` and `near` for one cache. Config wins over options passed in code.
- `cache.on_error`: `fail_open` (default) turns a backend failure into a logged
  cache miss, so a Redis outage slows the application down instead of taking it
  down. `fail_closed` returns the error. A backend that keeps failing is skipped
  for a while (`cache.breaker_failures`, `cache.breaker_cooldown`), so its
  timeouts are not paid on every request (see [When the backend is down](cache.md#when-the-backend-is-down)).
- **Your own backend:** implement the three-method `cache.Store` and register it:

  ```go
  cache.Module(cache.WithDriver(cache.StoreDriver("memcached",
  	func(ctx context.Context, in cache.OpenInput) (cache.Store, error) {
  		var cfg MemcachedConfig
  		if err := in.Config.Bind(in.Section("memcached"), &cfg); err != nil { return nil, err }
  		return newMemcachedStore(cfg), nil
  	})))
  ```

  The manager adds the codec, stampede protection, TTL jitter, near cache,
  metrics and the error policy. A backend that must build typed caches itself
  implements `cache.TypedProvider[K,V]`.

## Database

Full reference: [Database](database.md#more-than-one-database).

- The engine is `database.driver` (a `database/sql` driver name) with its
  dialect. Import the driver in `main` (`_ "github.com/jackc/pgx/v5/stdlib"`).
- Extra databases: declare in code with `db.WithDatasource("reporting")`,
  configure under `database.datasources.reporting`, get with `ds.Get("reporting")`.
  Each can use a different engine and have its own migrations (and its own
  `graft_migrations` history, `migrate` mode and drift check; `graft migrate ... --datasource reporting`
  or `--datasource all`, `/_graft/migrations` lists each).
- An engine Graft has no dialect for: `db.WithDialect("clickhouse", myDialect{})`.
- A transaction belongs to one datasource; there are no cross-database
  transactions.

## Messaging

Full reference: [Messaging](../async/messaging.md#choosing-the-broker-by-configuration).

- `messaging.driver` chooses the default broker; `messaging.brokers.<name>` adds
  others, each with its own driver. `brokers.Get(name)` returns the publisher,
  `brokers.Consumers(name)` the consumer runtime (ask during wiring).
- `outbox.broker` makes the outbox relay publish to a named broker.
- **Your own broker:** implement `messaging.Broker` and register it with
  `messaging.WithDriver(messaging.BrokerDriver("sqs", open))`.
  `messaging/messagingtest` has a conformance suite.

## Configuring in code instead of a file

Every backend can be given its settings in Go. A value set in code wins over the file, environment and flags.

```go
// The whole application, no YAML: same keys as the config file.
graft.Run(graft.WithConfig(config.FromMap(map[string]any{
    "database": map[string]any{"driver": "pgx", "dsn": os.Getenv("DB_DSN")},
    "cache":    map[string]any{"driver": "redis", "redis": map[string]any{"addrs": []string{"redis:6379"}}},
})), db.Module(), cache.Module(redis.Driver()))

// Database: settings in code; zero fields still get the usual defaults and validation.
db.Module(
    db.WithConfig(db.Config{Driver: "pgx", DSN: os.Getenv("DB_DSN")}),
    db.WithDatasource("reporting", db.DatasourceConfig(db.Config{Driver: "pgx", DSN: replicaDSN})),
)

// Cache: build the backend yourself (credentials never touch config).
store, _ := redis.New(redis.Options{Addrs: []string{"redis:6379"}, Password: pw, KeyPrefix: "orders:"})
cache.Module(cache.WithInstance("default", redis.Backend(store)))

// Messaging: build the broker yourself, default and named.
kb, _ := kafka.New(kafka.Options{Brokers: []string{"kafka:9092"}, TLS: tlsCfg})
messaging.Module(messaging.WithBroker(kb), messaging.WithNamedBroker("events", natsBroker))
messaging.WithBrokerFunc(func(c *config.Config, log *slog.Logger) (messaging.Broker, error) { /* lazy */ })
```

A custom backend is registered the same way (`cache.StoreDriver`, `messaging.BrokerDriver`, `db.WithDialect`).

### Mixing a file and code

The normal layers (flags, environment, `.env`, `config-<profile>.yaml`, `config.yaml`) keep working when you add code. Two core options layer values on top of what was loaded:

```go
graft.Run(
    graft.ConfigDefaults(map[string]any{"cache": map[string]any{"on_error": "fail_open"}}), // lowest: used only where no file/env/flag sets the key
    graft.ConfigOverride(map[string]any{"database": map[string]any{"dsn": vaultDSN()}}),     // highest: beats everything, flags included
    db.Module(), cache.Module(redis.Driver()),
)
```

Precedence per setting:

| Where you set it | Wins over | Loses to |
|---|---|---|
| `db.WithConfig` / `db.DatasourceConfig` (only the fields you set) | everything, including `graft.ConfigOverride` | (nothing) |
| `graft.ConfigOverride` | flags, env, `.env`, YAML | `db.WithConfig` for the fields it sets |
| flags > env > `.env` > `config-<profile>.yaml` > `config.yaml` | `ConfigDefaults`, struct-tag defaults | the above |
| `graft.ConfigDefaults` | struct-tag defaults | every other source |

Fields you leave out of `db.WithConfig` fall through to the layers below it, so `WithConfig(Config{DSN: x})` plus `max_open_conns` in YAML gives both.

Backends built in code, rather than set as values:

- **Cache:** an instance from `cache.WithInstance` is used as built and never reads config. Other instances come from `cache.driver` / `cache.instances.*`. Per-cache settings in `cache.caches.<name>` (`ttl`, `near`, `instance`) **win over** options passed in code, so ops can retune without a rebuild.
- **Messaging:** `WithBroker` / `WithBrokerFunc` **win over** `messaging.driver`. Named brokers can be a mix of `WithNamedBroker` and `messaging.brokers.<n>`. Consumer tuning (`concurrency`, `max_attempts`) always comes from `messaging.*`.
- `graft.WithConfig(cfg)` replaces the whole loaded config. Use it for an all-in-code app or tests, not to mix.

A common production split: structure and defaults in `config.yaml`, secrets from the environment (`APP_DATABASE_DSN`), and anything that needs code (a custom broker, a Redis client with special TLS) built in Go.

## Testing

- Use the in-memory drivers: they are the defaults, so a test needs no config.
- Swap one component: `graft.OverrideAs[...]`, or pass a ready backend
  (`cache.WithInstance("default", cache.StoreBackend(fake))`,
  `messaging.WithBroker(fake)`).
- `dbtest.New(t)` gives a private in-memory SQLite database per test.

## `graft doctor`

`graft doctor` builds the application without starting it. A configured driver
that is not registered, or a missing or invalid section, fails that build with
an error naming the key. On top of that it warns, in the prod profile, about
the in-memory broker, SQLite databases, secrets written in a YAML file, and
notes in-process caches and `fail_closed`.

## What this does not do

- **No hot swap.** A different backend needs a restart; Go cannot reload code.
- **No conditional modules.** `graft.Run` runs the modules you list. Optional
  behaviour is a config value read inside a module (or in `main`), as in
  [Modules and dependency injection](../concepts/modules-and-di.md).
- **Drivers are linked at build time.** A binary that must talk to both Postgres
  and MySQL links both drivers.
- **Named-broker consumers share the default tuning** (`messaging.concurrency`,
  `max_attempts`, backoff).
- **A cache name is created once per manager**; share the returned cache.
