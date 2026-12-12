# Events

In-process typed events: one part of an application announces that something happened and others react, without importing each other. Delivery is synchronous, asynchronous or after the transaction commits. **Pre-1.0.**

It is Spring's `ApplicationEventPublisher` and `@EventListener`, with
`@TransactionalEventListener` and `@Async` as options.

```go
graft.Run(
    db.Module(),
    events.Module(events.WithAfterCommit(db.AfterCommit)),
    OrdersModule(), MailModule(),
)
```

## Publish and subscribe

```go
type OrderPlaced struct{ OrderID int64 }

// orders: announce
func (s *Orders) Place(ctx context.Context, o Order) error {
    return s.db.Tx(ctx, func(ctx context.Context) error {
        if err := s.repo.Insert(ctx, &o); err != nil {
            return err
        }
        return events.Publish(ctx, s.bus, OrderPlaced{OrderID: o.ID})
    })
}

// mail: react (subscribe during wiring)
graft.Invoke(func(bus *events.Bus, m *Mailer) {
    events.Subscribe(bus, func(ctx context.Context, e OrderPlaced) error {
        return m.Confirm(ctx, e.OrderID)
    }, events.AfterCommit(), events.Async())
})
```

- A subscriber of type `T` receives events of type `T`. A subscriber of an
  **interface** type receives every event that implements it (an audit log
  subscribed to `Auditable`, for example).
- **Synchronous** (the default): subscribers run in the publisher's goroutine,
  in the order they subscribed. `Publish` returns their errors joined; every
  subscriber runs even if an earlier one failed. A panic is reported as an
  error. A synchronous subscriber inside the publisher's transaction takes
  part in it: its error can roll it back.
- **`Async()`**: the subscriber runs on the bus's worker pool. `Publish` does
  not wait, and the error is logged. Its context keeps the publisher's request
  id, trace and tenant, but not its cancellation (the request may end first).
  When the queue is full, `Publish` waits (backpressure), up to its context.
- **`AfterCommit()`**: delivery waits until the transaction in the
  publisher's context commits, and is dropped if it rolls back; with no
  transaction it is immediate. Nested transactions deliver when the outermost
  commits. The error can no longer fail the publish, so it is logged. Use it
  with `Async()` to keep slow work off the committing request.
- `Named("send-confirmation")` names a subscriber in logs and traces; each
  delivery is a span (`event <name>`).
- `Subscribe` returns a function that unsubscribes.

## Configuration

```yaml
events:
  workers: 4      # goroutines running Async subscribers
  queue: 1024     # Async deliveries waiting for a worker; Publish waits when full
```

The bus stops with the application: queued and running async deliveries are
finished first (within the shutdown timeout).

## Events or messaging?

Events stay inside one process and are lost if it crashes before an async or
after-commit subscriber runs. For other services, or for work that must
survive a crash, publish to a `messaging` topic, through the `outbox` when it
must follow a database write. A common combination: an after-commit event
subscriber that does the in-process part (cache invalidation, metrics), and
the outbox for the part other services rely on.

## Testing

`events.New(events.Config{}, nil)` gives a bus without the module. After
publishing to async subscribers, `bus.Wait(ctx)` waits until they finished.
