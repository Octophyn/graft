# Observability

Logs, traces and metrics: the primitives in the core that every module uses, and the `otel` module that exports them over OTLP. **`otel` is pre-1.0.**

## Logging, context and tracing in the core

In the root package, used by every module:

- **Logging:** `graft.NewLogger(w, profile, level)`. JSON in prod, readable in
  dev; request id, trace id and tenant are added from the context.
- **Context values:** `RequestID`, `TraceID`, `SpanID`, `TenantFrom`,
  `IdentityFrom` and their `With...` setters.
- **Tracing:** `StartSpan(ctx, kind, name, attrs...)`; `SetTracer` installs a
  backend (the otel module does). `InjectContext`/`ExtractContext`
  carry W3C `traceparent` through carriers such as message headers or DB rows.
- **Testing spans:** `tracetest.Install(t)` returns a `Recorder` of finished spans.

OpenTelemetry tracing and metrics export. **Pre-1.0.** `otel.Module()` installs a
tracer behind `graft.StartSpan`, so every request, SQL statement, transaction,
job and message becomes a span, and pushes metrics to an OTLP backend.

```go
graft.Run(otel.Module(), db.Module(...), web.Module(), ...)   // first, so tracing is on before the first request
```

Without it (or with `telemetry.enabled: false`) no tracer is installed and instrumented calls stay no-ops. The module name is `telemetry` in config.

## Configuration

```yaml
telemetry:
  enabled: true
  service_name: ""              # default: the application name
  exporter: otlp                # none | stdout | otlp
  endpoint: http://collector:4318   # OTLP/HTTP; "/v1/traces" is appended
  headers: ["api-key=..."]      # secret
  insecure: false               # allow http:// endpoints
  sample_ratio: 1               # fraction of NEW traces recorded; a caller's decision is kept
  metrics_exporter: otlp        # none | stdout | otlp (same endpoint/headers)
  logs_exporter: otlp           # none | stdout | otlp (same endpoint/headers)
  logs_level: info              # lowest level exported; the console output keeps its own
  metrics_interval: 30s
  batch_timeout: 5s
  export_timeout: 10s
```

| `exporter` | Effect |
|---|---|
| `none` (default) | Spans exist: trace ids reach logs and propagate to other services, nothing is exported |
| `stdout` | Print spans (development) |
| `otlp` | Export over OTLP/HTTP |

## What gets traced

Requests, SQL statements, transactions, outbound HTTP/gRPC, jobs and messages.
The incoming W3C `traceparent` is honoured; it is propagated through **database
rows** (jobs) and **message headers** (outbox → consumer), so one trace spans the
request, the job and the async consumer. Logs and error responses carry the
`trace_id`.

Skip noisy paths: `web.Tracing(web.TraceExcept("/healthz", "/metrics"))`.

## Metrics

`metrics_exporter` pushes everything `/metrics` serves (HTTP server and client,
DB pool, caches, jobs, messaging, outbox, runtime), histograms included.

## Logs

`logs_exporter` sends every record the application logs (at `logs_level` or
above) to the collector too, without changing the console output. A record
keeps its attributes, including `request_id`, `tenant` and `subject`, and is
linked to the trace and span it was logged in, so a backend can jump from a
log line to its trace. Records are batched (every `batch_timeout`); a collector
that is slow or down makes the bounded queue drop records, never block the
code that logs. Loggers your code derives (`log.With(...)`) are covered too.

Another destination of your own (a log shipper, an audit sink) can be added
the same way: `app.AddLogHandler(handler)` (Experimental), which returns a
function that removes it.

## Your own spans

```go
ctx, span := graft.StartSpan(ctx, graft.SpanInternal, "pricing.quote",
	graft.StringAttr("sku", sku), graft.IntAttr("qty", qty))
price, err := quote(ctx, sku, qty)
span.End(err)                       // a non-nil err marks the span failed
```

## Testing and custom exporters

`otel.WithSpanProcessor(p)` and `otel.WithMetricExporter(e)` inject processors
and exporters (tests capture spans this way); `tracetest.Install(t)` records
spans without OpenTelemetry at all.
