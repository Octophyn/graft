# Actuator

Health probes, Prometheus metrics, runtime introspection and the dev UI. The actuator discovers components by interface: there is nothing to register. **v1 API.**

```go
graft.Run(db.Module(), web.Module(), actuator.Module())
```

## Endpoints

| Path | Purpose |
|---|---|
| `/healthz` | Liveness. Fails only if the process cannot answer. Do **not** put dependencies here. |
| `/readyz` | Readiness: app fully started, not shutting down, every readiness check passes. Flips to DOWN the instant shutdown begins. |
| `/startupz` | Startup probe |
| `/metrics` | Prometheus text format: per-route HTTP metrics, DB pool, caches, jobs, messaging, outbox, runtime |
| `/_graft/info` | Build, runtime and lifecycle info |
| `/_graft/beans` | The DI graph |
| `/_graft/migrations` | Migration state per database: each migration, problems (edited, missing, dirty), schema drift |
| `/_graft/config` | Configuration with the source of every value; secrets masked |
| `/_graft/routes` | Registered routes |
| `/_graft/loggers` | Read or set the log level at runtime (`PUT {"level":"debug"}`) |
| `/_graft/pprof/{profile}` | Go profiles (`heap`, `goroutine`, `allocs`, `block`, `mutex`, `threadcreate`, `profile`, `trace`, ...) |
| `/_graft/` | Dev UI (requests, SQL with timings and an `N+1?` flag, outbound calls, jobs, messages) |

Every JSON answer is the response envelope ([Responses](../web/responses.md#the-response-envelope)). A probe
answers 200 with a success envelope whose `data` is the health report, or 503 with a failure
envelope (`code: "HEALTH_DOWN"`) whose `data` is the same report, so an orchestrator can keep
reading the status code alone:

```json
{"status":"failure","msg":"one or more health checks are failing","code":"HEALTH_DOWN",
 "request_id":"7f3c9a1e2b4d6f80","trace_id":"",
 "data":{"status":"DOWN","components":{"db":{"status":"DOWN","error":"dial tcp: connection refused","duration_ms":2000}}}}
```

`/metrics` (Prometheus text) and pprof profiles are not JSON and are written as they are; a
pprof error is a failure envelope.

## Configuration

```yaml
actuator:
  port: 9090        # management endpoints on their own listener; 0 = the main server
  host: ""
  token: ...        # >=16 chars; Bearer token required for /_graft/*; probes and /metrics stay open
  sensitive: auto   # beans/config/routes/loggers/pprof: on | off | auto (dev/test, or when token is set)
  details: auto     # failure messages in health responses: on | off | auto (dev/test only)
  devtools: auto    # dev UI: on | off | auto (on under `graft dev`); "on" is refused in prod
  check_timeout: 2s # per health check
  cache_ttl: 1s     # reuse health results so probes cannot hammer dependencies
  metrics: true
```

## Deployment styles

```yaml
# A. Private management port (recommended in prod)
actuator: { port: 9090, token: ${MGMT_TOKEN}, sensitive: on }

# B. Everything on the public port, sensitive endpoints off
actuator: { port: 0, sensitive: off }

# C. Local dev: defaults (auto) turn everything on
```

The server logs a warning at startup when management endpoints are reachable
with no token.

The token can come from a secret manager (`token: ${azkv://shop-vault/mgmt-token}`,
see [Secrets](../security/secrets.md)). When it is rotated the new token works at once and
the previous one keeps working for `secrets.rotation_grace` (5m), so a scraper
is not cut off while its configuration catches up.

## Health checks

Any component implementing `graft.HealthChecker` is included in readiness
(`*db.DB` does). Add your own:

```go
graft.Invoke(func(h *actuator.Health, c *PaymentsClient) {
	h.Add("payments", c.Ping)            // readiness
	h.AddLiveness("loop", c.LoopAlive)   // liveness; only for "process is wedged"
})
```

## Metrics

Components implementing `graft.MetricsSource` are polled at scrape time. For
your own, use the dependency-free registry:

```go
graft.Invoke(func(m *actuator.Metrics) {
	orders := m.Counter("orders_created_total", "Orders created.", "channel")
	orders.With("web").Inc()                 // keep the handle on hot paths
	m.Gauge("queue_depth", "Pending items.").With().Set(12)
	m.Histogram("order_seconds", "Order latency.", []float64{.01, .1, 1}, "route")
})
```

Do not use unbounded values (user ids, tenant ids) as labels.

## Related

`otel.metrics_exporter: otlp` pushes the same metrics to an OpenTelemetry backend
([Observability](observability.md)).
