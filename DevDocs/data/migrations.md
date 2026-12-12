# Migrations

SQL migrations embedded in the binary, checked against the database at every start, applied automatically in development and as a deploy step in production.

The **migration files in your repository are the source of truth for the schema**:
embedded SQL, applied in version order, each recorded in the `graft_migrations`
table with a checksum. There is no model-to-schema generation; the Repository only
maps structs onto tables your migrations created.

```
migrations/001_create_notes.up.sql
migrations/001_create_notes.down.sql      (optional; needed to revert)
migrations/002_note_index.up.sql
```

```go
//go:embed migrations/*.sql
var migrationFiles embed.FS

db.Module(db.WithMigrations(migrationFiles, "migrations"))
```

`graft migrate new add_orders` writes the next numbered pair; `graft migrate lint`
checks the files without a database (run it in CI). Never edit a migration that has
been applied anywhere: add a new one.

## What each environment does (`database.migrate`)

| Value | At startup |
|---|---|
| `on` | apply pending migrations |
| `off` | do nothing; log a warning if migrations are pending, drifted or dirty |
| `check` | apply nothing and **refuse to start** unless the database is exactly at what this build ships (see below). Read-only: works with a database account that cannot run DDL |
| `auto` (default) | `on`, except in the `prod`/`production` profiles, where it is `off` |

The recommended production pattern: a **deploy step migrates**, the replicas run
with `migrate: check`, so a replica that is rolled out against the wrong schema
fails fast instead of serving errors.

```
# deploy step (the application's own binary: same files, drivers and config)
GRAFT_TOOL="migrate up" ./app          # or: graft migrate up --bin ./app
# replicas
APP_DATABASE_MIGRATE=check ./app
```

## The checks (and what each one protects)

Run before every `up`/`down`, at a `check` startup, and by `graft migrate check`:

| Problem | Meaning | Stops `up`/`down` |
|---|---|---|
| checksum mismatch | an applied `.up.sql` was edited | yes |
| missing file | applied, but its file is gone | yes |
| out of order | a new file is numbered below the latest applied version | yes |
| dirty | a run was interrupted or failed part-way (see below) | yes |
| down-file drift | an applied migration's `.down.sql` was edited | no (warning; fails `check --strict`) |
| **schema drift** | a table or index changed or vanished outside the migrations (a manual `ALTER`) | no (logged); fails `check` |
| pending | migrations this build ships that are not applied | fails `check` |

**Schema drift.** After each `up`/`down` Graft stores a fingerprint of the live schema
(a hash per table, column set, index and constraint) on the newest history row. `check`
compares the live schema with it. Objects that did not exist then are not reported (other
tools may add tables), and the framework's own `graft_*` tables are ignored. After a
deliberate manual change, `graft migrate accept-schema` records the live schema as expected.
(Postgres, MySQL and SQLite; a custom dialect needs `SchemaObjects` to take part.)

## Transactions, dirty state and `-- graft:no-transaction`

Each migration runs in its own transaction together with its history row, so on Postgres and
SQLite a failure rolls the migration back whole and earlier ones stay applied. **MySQL commits
DDL implicitly**, so it cannot do that. Therefore, on MySQL, and for any file whose leading
comment block holds

```sql
-- graft:no-transaction
CREATE INDEX CONCURRENTLY orders_user ON orders (user_id);   -- Postgres: not allowed in a transaction
```

the migration is recorded as **dirty** first and cleared when it finishes. If it fails or the
process dies midway, the migration stays dirty and every later `up`/`down` refuses until you
look at the schema and say what is true:

```
graft migrate resolve 7 --applied       # the change is in place: keep the record
graft migrate resolve 7 --rolled-back   # it is not: drop the record, `up` will run it again
```

MySQL migrations with several statements need `multiStatements=true` in the DSN.

## Concurrency

On Postgres and MySQL `up`/`down` hold a cluster-wide advisory lock on one dedicated
connection (so the pool needs `max_open_conns >= 2`), so replicas starting together apply each
migration once. A holder that is stuck or crashed makes the others fail after
`migrate_lock_timeout` instead of hanging the deploy.

## Commands

`graft migrate up [--to V] [--dry-run]`, `down [N | --to V] [--dry-run] [--yes]`, `status [--json]`,
`check [--strict] [--json]`, `resolve V --applied|--rolled-back`, `accept-schema`, plus
`--datasource NAME|all` for databases declared with `WithDatasource`. They run the application in
tool mode (`GRAFT_TOOL`), nothing is started. In a `prod` profile `down`, `resolve` and
`accept-schema` need `--yes`. `check` exits non-zero on anything above: use it in CI/CD after a
deploy step, or before one to find out what is pending.

From Go, the same operations are on `d.Migrator()`: `Up`, `UpTo`, `Down`, `DownTo`, `Pending`,
`Status`, `Check`, `Resolve`, `AcceptSchema`.

## Observability

* actuator `GET /_graft/migrations`: per datasource, every migration's state, problems, schema drift.
* metrics: `db_migrations_pending`, `db_migrations_problems`, `db_migrations_warnings`,
  `db_migrations_dirty` (alert on the last two being non-zero).
* each applied migration is logged with its duration.

Other modules that keep tables (`jobs`, `outbox`) create their own `graft_*` tables with `auto_migrate`.
