# Project structure

How to order modules in `graft.Run`, four ways to lay out a service as it grows, and which building block to use for each kind of work.

## Module ordering

List order controls *side-effecting startup*, not dependency resolution.

```go
graft.Run(
	otel.Module(),        // first: tracing is on before the first request, job or message
	db.Module(),          // before web: connected and migrated before serving
	resilience.Module(),
	httpclient.Module(),
	cache.Module(),
	jobs.Module(),
	messaging.Module(),
	outbox.Module(),
	web.Module(),
	rpc.Module(),
	actuator.Module(),
	security.Module(),
	tenancy.Module(),
	// your feature modules
)
```

## Four ways to lay out a service

All four use the same framework API. Choose by team size and how much you expect
the service to grow.

### 1. Single package (small services, prototypes)

```
shop/
  main.go          graft.Run(web.Module(), ShopModule())
  shop.go          types, handlers, ShopModule()
  config/config.yaml
```

One `ShopModule()` with `Provide` + `web.Routes`. Fastest to read; split when a
file passes a few hundred lines.

### 2. Feature modules (the default)

```
shop/
  main.go                      graft.Run(infra..., users.Module(), orders.Module())
  internal/users/{module.go, handlers.go, store.go, types.go}
  internal/orders/{module.go, handlers.go, service.go, types.go}
  config/
```

Each feature package exports one `Module()` and keeps everything else
unexported. Features talk through exported interfaces, wired with `ProvideAs`.
This is what `graft new` generates (`internal/hello`).

### 3. Layered inside a feature

```
internal/orders/
  module.go        graft.NewModule("orders", Provide(...), web.Routes(...))
  handlers.go      transport only: map Req → service call → Res
  service.go       business rules, owns transactions (db.Tx)
  store.go         repositories (db.Repository), SQL
```

Rule of thumb from `e2e/notes.go`: **transactions live in the service,
not in handlers**; handlers translate between the typed request/response and
service calls.

### 4. Ports and adapters (hexagonal)

```
internal/billing/
  port.go          type Payments interface { Charge(ctx, ...) error }
  service.go       depends only on ports
  adapters/stripe  implements Payments over httpclient
  adapters/fake    in-memory, for tests
  module.go        ProvideAs[Payments](stripe.New)
```

Tests swap adapters with `graft.OverrideAs[Payments](fake.New)`; no mocks of
framework types needed.

## Choosing sync vs async work

| Need | Use |
|---|---|
| Do it before replying | Call the service directly, inside `db.Tx` if it writes |
| Do it later, once, with retries | [jobs](../async/jobs.md): enqueue inside the transaction |
| Tell other services something happened | [outbox](../async/outbox.md) + [messaging](../async/messaging.md): publish inside the transaction |
| Run on a schedule | `jobs.Add(scheduler, name, jobs.Cron(...), job, payload)` |
| Push to the browser | SSE / WebSocket in [web](../web/streaming.md) |

## Choosing how to talk to other services

| Need | Use |
|---|---|
| HTTP/JSON | [httpclient](../operations/http-client.md) (retries, breaker, trace forwarding) |
| gRPC | [rpc](../operations/grpc.md) client (`rpc.Dial`, `rpc.Call`) |
| Any dependency you want to protect yourself from | wrap in a [resilience](../operations/resilience.md) policy |
