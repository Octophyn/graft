# Messaging

Typed topics, consumers with retries and dead-lettering, and brokers chosen by configuration: in-memory, Kafka, NATS JetStream, RabbitMQ or Amazon SNS and SQS. **Pre-1.0.**

`messaging.Module()` provides `messaging.Publisher`/`Broker` and
`*messaging.Consumers`. The default broker is in memory; each driver is a module
of its own, registered once and selected by `messaging.driver`
([Messaging drivers](messaging-drivers.md)).

```go
graft.Run(messaging.Module(), ...)                                  // in-memory broker
graft.Run(messaging.Module(kafka.Driver(), nats.Driver()), ...)     // messaging.driver: kafka | nats | memory
graft.Run(messaging.Module(messaging.WithBroker(myBroker)), ...)    // a broker you built
```

## Topics: declared once

```go
type OrderCreated struct {
	OrderID int64  `json:"order_id"`
	Total   int64  `json:"total"`
}

var OrderCreatedTopic = messaging.NewTopic[OrderCreated]("orders.created",
	messaging.WithVersion[OrderCreated](1))          // WithCodec[T](c) for non-JSON
```

Both publisher and subscriber use the same value, so they agree on the type.
Each topic has a dead-letter topic: `OrderCreatedTopic.DLQ()`.

### Payload formats

JSON is the default. Each other format is its own module, so its dependency is
only pulled in by applications that use it:

```go
// protobuf (messaging/protobuf): generated messages, as on a gRPC API
var Placed = messaging.NewTopic[*orderpb.OrderPlaced]("orders.placed",
    messaging.WithCodec(protobuf.Codec[*orderpb.OrderPlaced]()))

// Avro (messaging/avro), schema in code; `avro:"name"` struct tags
var Created = messaging.NewTopic[OrderCreated]("orders.created",
    messaging.WithCodec(avro.MustCodec[OrderCreated](orderSchema)))

// Avro with a schema registry (Confluent, Redpanda, Apicurio, Karapace)
reg, err := avro.RegistryFromSection(cfg, "messaging.schema_registry")
var Created = messaging.NewTopic[OrderCreated]("orders.created",
    messaging.WithCodec(avro.MustRegistryCodec[OrderCreated](reg, "orders.created-value", orderSchema)))
```

```yaml
messaging:
  schema_registry:
    url: https://registry.internal:8081         # https required (allow_insecure: true for local only)
    username: orders-svc                        # or token: for a bearer token
    password: ${awssm://prod/registry#password} # a secret reference, never a literal
```

With the registry, the schema is registered under its subject on the first
publish (the registry's compatibility rule can refuse an incompatible change
there), and messages use the standard wire format (a zero byte, the 4-byte
schema id, the Avro body), so other registry-aware consumers (Java, Python,
Kafka Connect) read them. A consumer reads a message written with an older or
newer compatible schema into its own by Avro schema resolution: a field added
with a default gets the default; a field it does not know is dropped. Schemas
and registrations are cached, so the registry is asked once per schema per
process. The `graft-content-type` header says which format a message is in.

## Publish

```go
// A. Directly (no atomicity with your database)
err := OrderCreatedTopic.Publish(ctx, pub, OrderCreated{...},
	messaging.Key("42"),                // same key => same partition => ordered
	messaging.Header("source", "web"),
	messaging.WithID("order-42"))       // stable id for deduplication

// B. Atomically with your data: see outbox.md  (recommended)
outbox.Publish(ctx, ob, OrderCreatedTopic, OrderCreated{...})
```

## Subscribe

```go
graft.Invoke(func(c *messaging.Consumers, h *Billing) {
	messaging.Subscribe(c, OrderCreatedTopic, "billing", h.OnOrderCreated,
		messaging.Concurrency(8),
		messaging.MaxAttempts(5),
		messaging.Backoff(func(attempt int) time.Duration { return time.Duration(attempt) * 200 * time.Millisecond }),
		messaging.Timeout(10*time.Second),
		messaging.From(messaging.Earliest))   // a new group's start position; default `messaging.Latest`
})
```

Handler contract: return `nil` to acknowledge; an error is retried with backoff
up to the attempt limit, then the message moves to the dead-letter topic with the
reason (headers `HeaderError`, `HeaderAttempts`, `HeaderGroup`). Wrap an error
with `messaging.Permanent(err)` to skip retries. `messaging.NoDeadLetter()`
drops instead of dead-lettering.

A failing message **blocks its partition** while it waits to retry, which
preserves ordering. Within a partition messages are processed in order;
`Concurrency` is the number processed at once (also the in-flight backpressure
limit).

`messaging.MetaFrom(ctx)` gives the handler the message `ID` (stable across
redelivery: deduplicate on it), topic, group, key, partition, offset, headers
and attempt counts. Delivery is **at-least-once**: wrap handlers that write in
`outbox.Idempotent` ([Transactional outbox and inbox](outbox.md)).

## Choosing the broker by configuration

```go
messaging.Module(kafka.Driver(), nats.Driver(), rabbitmq.Driver(), sqs.Driver())   // registers the drivers; config selects one
```

```yaml
messaging:
  driver: kafka                    # default broker: memory (built in) | kafka | nats | rabbitmq | sqs | any registered driver
  kafka: { brokers: [kafka-1:9092] }      # the driver's own section: messaging.<driver>
  brokers:                         # more named brokers, each with its own driver
    notifications:
      driver: nats
      nats: { url: "nats://nats:4222" }   # messaging.brokers.<name>.<driver>
```

Inject `*messaging.Brokers` for the named ones:

```go
graft.Invoke(func(b *messaging.Brokers) error {
	pub, err := b.Get("notifications")            // publish: topic.Publish(ctx, pub, v)
	c, err := b.Consumers("notifications")        // subscribe: messaging.Subscribe(c, topic, "group", handler)
	...
})
```

Named brokers are opened on first use and closed on shutdown; their consumers
start and drain with the application, so request `Consumers(name)` during wiring
(after the application starts it returns an error). They use the default
`messaging.concurrency`, `max_attempts` and backoff. `outbox.broker: <name>`
makes the outbox relay publish to a named broker. `WithBroker` / `WithBrokerFunc`
still work and take precedence over `messaging.driver`; `WithNamedBroker(name, b)`
supplies a ready broker in code. Your own driver:
`messaging.WithDriver(messaging.BrokerDriver("sqs", open))`. See [Choosing backends by configuration](../data/backends.md).

## Configuration

```yaml
messaging:
  driver: memory
  concurrency: 8
  max_attempts: 5
  backoff_base: 500ms
  backoff_max: 30s
  handler_timeout: 0s       # 0 = unbounded
  partitions: 4             # in-memory broker only
```

The in-memory broker has retention: a message is dropped once every group has
acknowledged it and it is older than the most recent 1,000 of its partition
(`(*Memory).Retain(n)`). Unacknowledged messages are never dropped. So a consumer that falls behind holds memory in proportion to its lag, as it would
hold disk on Kafka: in the e2e app's soak, a consumer slowed by database contention fell
43,000 messages behind in an hour, which took about 27 MB of heap. Watch
`messaging_consumer_lag`. A lag that keeps growing means the consumer cannot keep up, and
its memory grows with it.

## Writing a driver

Implement `messaging.Broker` (`Publish`, `Subscribe`, `Close`) and register it
with `messaging.WithDriver(messaging.BrokerDriver("sqs", open))` (selected by
`messaging.driver: sqs`), or pass a ready one with `WithBroker`. `messaging/messagingtest` has a conformance suite for drivers.

## Tracing

The W3C `traceparent` travels in message headers, so a trace spans the request,
the outbox relay and the consumer.
