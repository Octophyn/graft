# Transactional outbox and inbox

Publish events atomically with database writes, and consume them effectively exactly once. **Pre-1.0.**

`outbox.Module()` provides `*outbox.Outbox`, `*outbox.Inbox` and the relay. It needs `db.Module()`
and `messaging.Module()`.

**The problem:** "save the order, then publish the event" can lose the event if
the process dies between the two, or publish an event for a rolled-back order.
**The fix:** write the event in the same database transaction as the data; a
relay publishes committed events to the broker.

```go
graft.Run(db.Module(...), messaging.Module(), outbox.Module(), ...)
```

## Publishing

```go
db.Tx(ctx, d, func(ctx context.Context) error {
	if err := orders.Insert(ctx, &o); err != nil { return err }
	return outbox.Publish(ctx, ob, OrderCreatedTopic, OrderCreated{OrderID: o.ID},
		messaging.Key(strconv.FormatInt(o.ID, 10)))
})
```

The event exists if and only if the order does. Outside a transaction `Publish`
fails with `outbox.ErrNoTransaction` (`require_transaction`). Publishing the same
`messaging.WithID` twice stores it once.

## Databases

Postgres, MySQL (8.0 or later) and SQLite. On MySQL the tables use `LONGTEXT`
bodies (a message may be larger than `TEXT`'s 64 KB) and `DATETIME(6)` times
(the relay orders by write time to the microsecond). The leader lease is two
statements there instead of one upsert, with the same guarantee: one active
relay. The outbox's whole test suite runs against each of them (MySQL: `make
integration`).

## The relay

A relay in each process polls committed rows and publishes them. It is **leader
elected through a database lease**, so running it on every instance is safe; if
the active one dies another takes over after at most `lease_ttl`. Delivery to
the broker is at-least-once.

Each relay step (the lease check, a publishing cycle, cleanup) is bounded by
`lease_ttl`: past it another instance may hold the lease anyway. A stalled
database or broker makes the relay report the failure and retry with backoff;
a broker that stops answering is treated as an outage, so nothing is charged to
the messages and none is parked for it (chaos tests).

## Consuming exactly once (effectively)

Brokers redeliver, so consumers must tolerate duplicates. `outbox.Idempotent`
records the message id in the **same transaction** as your write, turning
duplicates into one effect:

```go
graft.Invoke(func(c *messaging.Consumers, in *outbox.Inbox, d *db.DB) {
	messaging.Subscribe(c, OrderCreatedTopic, "billing",
		outbox.Idempotent(in, "billing", func(ctx context.Context, ev OrderCreated) error {
			_, err := d.Exec(ctx, "INSERT INTO invoices (order_id) VALUES (?)", ev.OrderID)
			return err
		}))
})
```

For finer control use `in.Once(ctx, "billing", func(ctx context.Context) error {...})`.

## Configuration

```yaml
outbox:
  relay: true                 # run the relay in this process
  poll_interval: 500ms
  batch_size: 100
  lease_ttl: 15s
  retention: 24h              # published rows kept for inspection
  inbox_retention: 168h       # must comfortably exceed how long your broker can redeliver
  require_transaction: true
  broker: default             # broker the relay publishes to: default, or a name under messaging.brokers
  auto_migrate: true
```

## Styles

| Style | When |
|---|---|
| Outbox publish + `Idempotent` consumer | Default for events that must not be lost or duplicated in effect |
| Direct `Topic.Publish` | Fire-and-forget telemetry where loss is acceptable |
| Job instead of event | Work owned by this service ([jobs](jobs.md)) |

See `e2e/messaging.go` and `e2e/notes.go` for the complete flow,
including dead-lettering a message that can never succeed.
