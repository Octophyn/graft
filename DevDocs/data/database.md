# Database

The data layer over `database/sql`: a pool with health and metrics, dialects for Postgres, MySQL and SQLite, credentials from code or secrets, and several databases in one application. **v1 API.**

Data layer over `database/sql`. **v1 API.** Provides `*db.DB` (pool, health
check, metrics, migrations) and the building blocks you compose: `Repository`,
`Tx`, `QueryAll`/`QueryOne`.

```go
graft.Run(
	db.Module(db.WithMigrations(migrationFiles, "migrations")), // before web.Module()
	web.Module(),
	NotesModule(),
)
```

Import a `database/sql` driver yourself (`_ "github.com/jackc/pgx/v5/stdlib"`,
`_ "modernc.org/sqlite"`, a MySQL driver). Dialects are built in for `pgx`,
`postgres`, `pq`, `sqlite`, `sqlite3`, `mysql`, `mariadb`; others via
`db.RegisterDialect(driver, dialect)` or `db.Module(db.WithDialect(driver, dialect))`.

## Writing a dialect

`db.Dialect` has the five methods every database must answer (`Name`,
`Placeholder`, `Quote`, `SupportsReturning`, `IsRetryable`), and they never
change. Everything else is a capability your dialect may also implement:

| Interface | Implement it to get |
|---|---|
| `db.AdvisoryLocker` | a cluster-wide migration lock, so instances starting together do not both migrate (the pool then needs at least two connections) |
| `db.SchemaIntrospector` | schema drift detection (`graft migrate check`, `database.migrate: check`) |
| `db.TransactionalDDL` | say `false` if a failed migration's DDL does not roll back (the migrator then reports the version dirty) |

A dialect with only the five core methods works: migrations run without a lock
and drift is not checked. New capabilities will arrive as new interfaces, so a
dialect written today keeps compiling.

## Configuration

```yaml
database:
  driver: pgx                       # required
  dsn: postgres://user:pw@host/db   # required; secret; use DATABASE_DSN-style env in prod
  max_open_conns: 25
  max_idle_conns: 5
  conn_max_lifetime: 30m
  conn_max_idle_time: 5m
  ping_timeout: 5s
  acquire_timeout: 3s               # longest wait for a free pooled connection
  migrate: auto                     # on | off | check | auto (on except in prod profiles, where off)
  migrate_lock_timeout: 60s         # longest wait for the cluster-wide migration lock
```

### Connecting in code

When a driver name and a DSN are not enough (cloud IAM sign-in to AWS RDS, Cloud SQL or
Azure, passwords from a secret manager that rotate, MySQL with a private CA, a custom
dialer or a vendor's connector), give the module a function that builds a
`database/sql/driver.Connector`. It is called once per database; the connector is then
asked for every new pooled connection, so a token fetched there stays fresh:

```go
db.Module(db.WithConnector(func(in db.ConnectInput) (driver.Connector, error) {
	pc, err := pgx.ParseConfig(in.Config.DSN)   // the DSN without a password
	if err != nil {
		return nil, err
	}
	return stdlib.GetConnector(*pc, stdlib.OptionBeforeConnect(func(ctx context.Context, c *pgx.ConnConfig) error {
		c.Password, err = rdsToken(ctx, c.Host, c.User)   // a fresh IAM token per connection
		return err
	})), nil
}))
```

MySQL with a private CA, without registering a global TLS configuration:

```go
db.WithConnector(func(in db.ConnectInput) (driver.Connector, error) {
	mc, err := mysql.ParseDSN(in.Config.DSN)
	if err != nil {
		return nil, err
	}
	mc.TLS = &tls.Config{RootCAs: myCAs}
	return mysql.NewConnector(mc)
})
```

`WithConnector` covers the default database and every `WithDatasource`
(`in.Datasource` tells them apart); `db.DatasourceConnector(f)` overrides it for one
datasource, and `db.TenantConnector(f)` does the same for `NewTenantDBs` (`in.Tenant` is
the tenant id). `driver` still selects the SQL dialect and must be set; `dsn` is passed to
the function in `in.Config`. A function error fails startup, naming the datasource.

### When the database stalls

If every pooled connection is busy (a stalled or overloaded database), a statement or
transaction waits for one for at most `acquire_timeout`, then fails with
`db.ErrPoolTimeout`: a retryable **503 `DB_POOL_TIMEOUT`**, instead of hanging until the
request's own deadline and answering 500. Time spent *running* a statement is not limited by
it (use the endpoint `Timeout`). The bound applies to `Exec`, `Query`, `QueryRow`, `Tx` and
the repository. `QueryRow` returns a `*db.Row` (same `Scan` as `*sql.Row`); the pool timeout
comes out of `Scan`/`Err`. Going through `Pool()` directly is not bounded.

The health check (and so `/readyz`) uses its own reserved connection: a saturated pool does
not make the pod unready, only a database that does not answer a ping does. Watch
`db_pool_*` metrics (in use, wait count, wait duration) for pool pressure.

### Rotated credentials

When the DSN (or part of it) comes from a secret reference
(`dsn: ${vault://database/creds/shop#...}`, `${awssm://prod/shop/db#dsn}`, see
[Secrets](../security/secrets.md)) and the secret changes, the pool opens its new
connections with the new DSN and closes its idle ones; connections in use finish
their work and are retired by `conn_max_lifetime` (keep it shorter than a
dynamic credential's lease). Named datasources do the same. A database opened
through `WithConnector` is left alone: the connector fetches its credentials
itself.

### SQLite under concurrent writes

SQLite allows one writer at a time, and a writer that finds the database locked retries by
sleeping until `busy_timeout` runs out. Waiters are not queued, so under steady concurrent
writes an unlucky one can lose every retry and fail with `database is locked (SQLITE_BUSY)`
(a 500 whose cause the access log shows). Graft applies no pragmas of its own; set them in
the DSN:

```yaml
database:
  driver: sqlite
  dsn: "file:app.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
  max_open_conns: 4
```

- `journal_mode(WAL)`: readers run alongside the writer.
- `synchronous(NORMAL)`: with WAL, syncs to disk at checkpoints instead of on every commit. A
  power loss can lose the last commits, but never corrupts the database.
- `_txlock=immediate` (the `modernc.org/sqlite` driver): a transaction takes the write lock at
  `BEGIN`, so one that reads and then writes cannot fail half way.
- A small pool: writers queue in order for a connection in Go instead of competing in
  SQLite's busy loop. Keep at least 2 connections, because a `RequiresNew` transaction needs
  a second one while the first is open.

Measured with the e2e app under the soak load on a real disk (btrfs), over 3 minutes:

| Setup | Requests | Failed | Consumer lag at the end |
|---|---|---|---|
| WAL only, 8 connections | 13.6k | 10 | 2,719 |
| All four settings, 4 connections | 32.9k | 0 | 10 |

The jobs worker, the outbox relay and the message consumers share the same pool and the same
writer. Above a few hundred writes a second, use Postgres.

#### Keep the write-ahead log small

In WAL mode every commit is appended to the `-wal` file, and a checkpoint copies it back into
the database. SQLite can only start the file over once no reader still uses it, and its
automatic checkpoints never wait for that. So a server that always has some request reading
never resets the log. In a 2-hour soak at about 160 writes a second, the e2e app's log
reached 2.4 GB. As it grew, commits and reads slowed: throughput fell by 40% and 566
requests failed with `DB_POOL_TIMEOUT` or `database is locked`, almost all after the first
half hour.

Under sustained writes, checkpoint on a timer with `PRAGMA wal_checkpoint(TRUNCATE)`. It
waits up to `busy_timeout` for the readers, copies the whole log back and truncates the
file. Also set `journal_size_limit` so the file shrinks after each reset:

```yaml
dsn: "file:app.db?...&_pragma=journal_size_limit(67108864)"   # 64 MiB
```

```go
func (c *Checkpointer) Run(ctx context.Context) error {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			for {
				var busy, frames, copied int
				err := c.db.Pool().QueryRowContext(cctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied)
				if err != nil || busy == 0 || cctx.Err() != nil {
					break
				}
				time.Sleep(50 * time.Millisecond) // see below
			}
			cancel()
		}
	}
}
```

Retry on `busy`. While a connection runs SQLite's own automatic checkpoint (after a commit
that took the log past 1,000 pages), a second checkpoint is refused at once, without waiting
for `busy_timeout`. Under load that is most of the time: in the soak, a checkpointer without
the retry was refused 6 times out of 6.

Measured with the e2e app under the soak load (about 190 requests a second, every
component writing to the one database), 40 minutes per row:

| Setup | Failed requests | Largest `-wal` |
|---|---|---|
| No checkpointer, btrfs | 84 (566 after 2 hours) | 911 MB at 1 hour, 2.4 GB at 2 |
| Checkpoint every 30 s without the retry, btrfs | 41 | 136 MB |
| Checkpoint every 10 s with the retry, btrfs | 27 | 207 MB, briefly |
| Checkpoint every 10 s with the retry, btrfs with copy-on-write off (`chattr +C`) | 0 of 516k | under 64 MB |
| Checkpoint every 10 s with the retry, database in RAM | 0 of 547k | under 64 MB |

The 27 failures on plain btrfs were retryable `503 DB_POOL_TIMEOUT`s, in a few bursts. They
match moments when syncing to the copy-on-write filesystem stalled the single writer, not
anything the checkpointer does. With copy-on-write turned off for the database directory, or
with the database in RAM, no request failed. On btrfs, run `chattr +C` on the directory
before the database files are created: files created afterwards inherit it, but existing
files keep copy-on-write. For sustained write load beyond this, use Postgres.

The e2e app's `sqlitewal.go` is a complete version, with a timeout, logging and a config
section. Graft does not run checkpoints itself, because how often to run them depends on the
workload. Postgres and MySQL need none of this.

## More than one database

Declare an extra database in code and configure its connection:

```go
db.Module(
	db.WithMigrations(migrations, "migrations"),
	db.WithDatasource("reporting", db.DatasourceMigrations(reportingFS, "reportingmigrations")),
)
```

```yaml
database:
  driver: pgx
  dsn: postgres://app@primary/app
  datasources:
    reporting:                      # same fields as the database section
      driver: pgx                   # may be a different engine
      dsn: postgres://app@replica/app
```

Inject `*db.Datasources` and ask by name (`"default"` is the usual `*DB`):

```go
func NewReports(ds *db.Datasources) (*Reports, error) {
	d, err := ds.Get("reporting")      // MustGet panics; Names() lists them
	...
}
```

Declared datasources are connected and migrated at startup (a missing key fails
startup naming it), report health and pool metrics (label `datasource`), and are
closed on shutdown. `db.NewRepository` and every `DB` method work on any of them.
A transaction belongs to the datasource that opened it; there are no
cross-database transactions. For an engine Graft has no dialect for:
`db.WithDialect("driver", dialect)` (Experimental) plus the driver's import.
See [Choosing backends by configuration](backends.md).

## Health and metrics

`*db.DB` implements `graft.HealthChecker` and `graft.MetricsSource`: it appears
in `/readyz` and `/metrics` (pool stats) automatically when the
[actuator](../operations/actuator.md) is installed. SQL statements and transactions are spans
([otel](../operations/observability.md)).
