# Distributed locks and leader election

Locks and leader election on the database you already run (`db/lock`, experimental): mutual exclusion across instances with fencing tokens, and one leader at a time.

Locks on the application's database (Postgres, MySQL, SQLite), with no extra
infrastructure. Experimental: the API may change in a minor release.

```go
graft.Run(db.Module(), lock.Module(),
    // Runs on one instance at a time; another takes over within the TTL if it dies.
    lock.Leader("billing-sync", (*Billing).Sync, lock.TTL(30*time.Second)),
    ...)

// One-off exclusive work: skipped (ErrHeld) if another instance is doing it.
err := locker.Do(ctx, "nightly-report", time.Minute, func(ctx context.Context, fence int64) error {
    return reports.Build(ctx) // ctx is cancelled if the lock is lost
})
if errors.Is(err, lock.ErrHeld) { /* another instance has it */ }
```

- `TryAcquire(ctx, name, ttl)` takes a lock or returns `ErrHeld`; `Acquire`
  waits for it. A `*Lock` renews itself every third of its TTL until
  `Release`. `Lost()` is closed, and `Context(ctx)` cancelled with cause
  `ErrLost`, if a renewal finds another holder or cannot reach the database
  before the lock expires.
- `Fence()` is a fencing token that grows with every new holder. Store it with
  what the work writes and refuse a smaller one, to stop a holder that stalled
  (a long pause past its TTL) from overwriting its successor.
- `Election` / `Leader`: every instance campaigns, the holder runs the
  function. Its context is cancelled when leadership is lost or the app stops.
  When the function returns, leadership is given up and the instance campaigns
  again. `IsLeader()` reports the state.
- Expiry uses the instances' clocks: keep them in sync (NTP) to well within the
  TTL. The TTL is the longest a failover takes after a crash; a clean shutdown
  releases at once.
- Locks live in the `graft_locks` table, created at startup
  (`lock.auto_migrate: false` and `lock.Schema(dialect)` to create it yourself).
