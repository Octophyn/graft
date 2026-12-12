# Transactions

Transactions with propagation, isolation levels, read-only mode, savepoints and automatic retry of serialization failures and deadlocks, plus tenant-scoped data access.

A transaction is carried by the context: every repository and query call made
with that context joins it. An error or panic rolls back; returning `nil`
commits.

```go
// style 1: method form
err := d.Tx(ctx, func(ctx context.Context) error {
	if err := notes.Insert(ctx, &n); err != nil { return err }
	return audit.Insert(ctx, &entry)
})

// style 2: generic form returning a value
note, err := db.Tx(ctx, d, func(ctx context.Context) (Note, error) { ... })

// style 3: options
db.Tx(ctx, d, fn, db.ReadOnly(), db.Retry(3), db.Isolation(sql.LevelSerializable))
```

| Option | Effect |
|---|---|
| `db.Nested()` | Inside an outer `Tx`: a **savepoint**, so a failing part can be undone while the rest continues (an error still propagates unless you handle it) |
| `db.RequiresNew()` | A separate transaction even if one is open |
| `db.ReadOnly()` | Read-only transaction |
| `db.Retry(n)` | Re-run the whole function up to n more times on a transient conflict (serialization failure, deadlock, busy), with jittered backoff. The function must be safe to re-run: use `AfterCommit` for outside effects. |
| `db.Isolation(level)` | Isolation level |

`db.AfterCommit(ctx, fn)` runs `fn` only once the data is durable; a rollback
drops it. Use it for logging, cache invalidation, notifications. `db.InTx(ctx)`
reports whether a transaction is open.

**Put transactions in services, not handlers.** Enqueue jobs
([jobs](../async/jobs.md)) and publish events ([outbox](../async/outbox.md)) inside the same
`Tx` so they exist if and only if the data does.

## Multi-tenant data

Three isolation models, all of which refuse to run without a tenant:
shared schema (`db.TenantColumn`), database per tenant (`db.TenantDBs`,
DSN with `{tenant}`, bounded by `db.MaxTenants`), and namespaced caches.
Details in [Multi-tenancy](tenancy.md). `db.Tenant(ctx)` returns the tenant for
hand-written SQL.
