# Graft architecture

How Graft is built, and why it is fast without giving up the conveniences of a
full framework. Every claim here points at the code or the test that proves it.
Measured numbers are in [BENCHMARKS.md](BENCHMARKS.md); the developer workflow
is in [DEVELOPER_EXPERIENCE.md](DEVELOPER_EXPERIENCE.md).

## The design in one paragraph

An application is a list of **modules**. Each module provides components
through **typed constructors**; the **container** wires them by type once, at
startup, and starts and stops them in dependency order. Configuration is
**layered** and bound into plain structs with validation. Nothing on the
request path uses reflection: `graft generate` writes the request binders,
validators, response encoders and constructor adapters as plain Go, and a
reflective fallback that behaves identically keeps the code working before
you generate. Integrations (web, databases, messaging, secrets, ...) are
**separate Go modules**, so an application only compiles and ships what it
imports.

```mermaid
flowchart TB
    run["graft.Run(graft.Name(...), web.Module(), db.Module(), yourModule)"]
    run --> cfg["config<br/>defaults < config.yaml < config-{profile}.yaml<br/>< .env < environment < flags<br/>+ secret references"]
    run --> di["di container<br/>typed constructors, wired once"]
    run --> life["lifecycle<br/>Start / Run / Stop in dependency order"]
    cfg --> mods
    di --> mods
    life --> mods
    mods["modules: providers, invokes, start/stop hooks"]
    mods --> web["web<br/>typed endpoints, SSE, WebSocket, docs"]
    mods --> db["db<br/>pool, migrations, transactions"]
    mods --> sec["security<br/>authn/authz, sessions, CSRF"]
    mods --> act["actuator<br/>health, metrics, ops endpoints"]
    mods --> async["jobs, messaging, outbox"]
    mods --> more["otel, cache, httpclient, resilience,<br/>rpc, tenancy, secrets/*"]
```

## Modules and the dependency graph

`graft.Run(opts...)` takes options and modules, in any mix. A module is a
named bundle of declarations:

```go
graft.NewModule("notes",
    graft.Provide(NewRepo),                    // *Repo, built from its parameters
    graft.ProvideAs[Notifier](NewMailer),      // bound to an interface
    graft.ProvideConfig[NotesConfig]("notes"), // a validated config section, injectable
    graft.Invoke(Routes),                      // runs once the graph is built
)
```

- **Constructor injection by type** (`di`): a constructor's parameters are its
  dependencies. Named, optional, lazy and multi-bindings exist
  (`di.Named[T]`, `di.Optional[T]`, `di.Lazy[T]`, `di.All[T]`), and
  conditional groups (`graft.When` with `graft.Property`, `graft.Profiles`,
  `graft.Missing[T]`, `graft.Present[T]`; `graft doctor` shows which applied).
- **Errors at startup, not at first use:** a missing provider or a cycle fails
  `graft.New`, with the chain of types that led there. `graft generate` checks
  the wiring it can see in source at build time and reports `file:line`.
- **Lifecycle:** a component opts in by implementing `Start`, `Stop` or `Run`;
  startup runs in dependency order and shutdown in reverse, bounded by a
  timeout. `Run` loops are cancelled on shutdown and a failing one stops the
  application.
- **No reflection on the request path:** the container resolves the graph
  once. Generated adapters call constructors directly; the 50-provider startup
  benchmark takes about 0.25 ms (`bench/startup_test.go`).

## Configuration

Layers, lowest to highest precedence: struct-tag defaults, `config.yaml`,
`config-{profile}.yaml`, `.env`, environment variables
(`<APP>_<SECTION>_<KEY>`), command-line flags. Every bound value remembers its
source, shown by `graft config explain` and the actuator.

- **Typed and validated:** `config.Bind[T](cfg, "section")` binds into a struct
  with `default`, `validate` (`required`, `min`, `max`, `oneof`) and `secret`
  tags. A section that fails validation stops startup.
- **Secrets by reference:** `${awssm://prod/db#password}`, `${vault://...}`,
  `${gcpsm://...}`, `${azkv://...}`, `${file:///run/secrets/x}`. Fetched with
  the platform's identity, always masked, never falling back to a lower layer
  when a fetch fails, refreshed on an interval and rotated without a restart
  (`config/secrets.go`).
- **Live reload, all or nothing:** values wrapped in `config.Dynamic[T]` are
  rebound on SIGHUP or a file change; if any section fails validation, nothing
  changes (`config/dynamic.go`).
- **Secure by default:** the default profile is `prod` (JSON logs, no dev
  tools, sensitive management endpoints closed without a token).

## The request path

A request to a typed endpoint passes through a fixed, short pipeline. The
order is set in one place (`web/router.go`, `defaultRouter`):

```mermaid
flowchart LR
    A[listener<br/>max_connections] --> B[request id + tracing<br/>one request copy]
    B --> C[access log]
    C --> D[recover]
    D --> E[secure headers]
    E --> F[body limit]
    F --> G[route match]
    G --> H[guard<br/>authn, authz, tenant]
    H --> I[bind + validate<br/>generated code]
    I --> J[handler<br/>with request timeout]
    J --> K[envelope<br/>generated encoder]
```

1. **Connections** are capped (`server.max_connections`, default 10,000):
   past it, new connections wait in the kernel queue instead of exhausting
   the process (`web/limits.go`).
2. **Request id and tracing** share one request copy; with no tracer
   installed, tracing costs one atomic load (`web/tracing.go`).
3. **Recover, secure headers, body limit:** a panic becomes a 500 envelope,
   security headers are set, bodies are bounded (`server.max_body_bytes`).
4. **The guard** checks the endpoint's declared access (`Auth`, `Public`,
   roles, scopes, tenant) before any binding: deny by default
   (`security.default_access: authenticated`).
5. **Binding and validation** run generated code: path, query, header and
   cookie parameters and the JSON, form or multipart body, with the declared
   rules, and every violation reported at once (`web/codegen.go`).
6. **The handler** runs with a deadline (`server.request_timeout`, default
   30s), so a stalled dependency cannot hold requests open.
7. **The response** is one JSON envelope for success and failure alike,
   written by the generated encoder for the response type, with stable error
   codes:

```json
{"status":"success","msg":"","code":"OK","request_id":"9f2c…","trace_id":"…","data":{…}}
{"status":"failure","msg":"user not found","code":"USER_NOT_FOUND","request_id":"…","trace_id":"…","data":null}
```

An endpoint is one typed declaration, so every route is documented, validated
and guarded the same way (static files have their own `web.Static`; the plain
`http.Handler` mount, `Router.Handle`, is `Internal:`, for the security
module's protocol endpoints):

```go
web.Get(r, "/notes/{id}", web.Endpoint[IDReq, Note]{
    Name: "notes.get", Summary: "One note",
    Auth: web.Scopes("notes:read"),
    Fails: []*errs.Error{ErrNotFound},
    Run: svc.Get, // func(ctx context.Context, in IDReq) (Note, error)
})
```

## Generated code, and a fallback that behaves identically

```mermaid
flowchart LR
    src["your Go source<br/>request types, response types,<br/>constructors, doc comments"] --> gen["graft generate"]
    gen --> out["graft_gen.go<br/>binders, validators,<br/>response encoders,<br/>constructor adapters, docs"]
    out --> rt["runtime picks the generated<br/>path when present"]
    rt -. "GRAFT_NO_CODEGEN=1" .-> refl["reflective path<br/>(same behaviour)"]
```

- **What is generated:** request binders and validators, JSON response
  encoders (the same bytes as `encoding/json`), typed constructor adapters,
  and the API documentation taken from Go doc comments.
- **Proved equal:** conformance tests send the same requests to both paths
  and require identical responses (`web/internal/codegentest`); the response
  encoders are compared byte for byte with `encoding/json` over hundreds of
  random values in every shape; CI runs the end-to-end suite with and without
  generated code (`make generate-check`).
- **Safe across upgrades:** generated files reference a protocol constant
  (`web.GeneratedCodeV2`, `di.GeneratedCodeV1`), so a file generated by a
  different Graft fails the build with a message, not at runtime.

## Errors

One model (`errs`): a stable machine-readable code, a safe message, optional
details, and the HTTP and gRPC status it maps to. `errors.Is` matches by code.
Unknown errors become `INTERNAL` with a generic message, so internal details
never reach clients. Endpoints declare the errors they can return (`Fails`),
which feeds the docs and the contract checks in tests.

## Background work and messaging

- **Jobs** (`jobs`): durable queue in the application's database, retries with
  backoff, dead letters, unique jobs, batches, a cron scheduler that fires once
  across instances. Every database step has a deadline, so a stalled database
  cannot wedge a worker.
- **Messaging** (`messaging` + `kafka`, `nats`, `rabbitmq`, `sqs`): typed
  topics, consumer groups, per-key ordering, retries, dead-letter topics; JSON,
  protobuf or Avro payloads (`messaging/protobuf`, `messaging/avro`, with a
  schema registry); an in-memory broker for development and tests.
- **Events** (`events`): typed in-process events, delivered synchronously,
  asynchronously, or after the surrounding transaction commits.
- **Outbox and inbox** (`outbox`): an event is written in the same transaction
  as the data and published after commit by a leader-elected relay; the inbox
  makes consumers effectively exactly-once. The W3C `traceparent` travels
  through job rows and message headers, so one trace covers HTTP → database →
  broker → consumer → job.

## Isolation by module boundaries

Each integration is its own Go module. The core depends only on a YAML parser;
`web` adds nothing outside the standard library and the core; drivers (pgx,
franz-go, nats.go, go-redis, the cloud SDKs) are pulled in only by the module
that needs them. An application that does not use Kafka does not compile or
ship Kafka.

| Promise | Modules |
|---|---|
| v1 API (frozen, checked by `make api-check`) | `graft` (core), `web`, `db`, `actuator`, `security`, `test` |
| pre-1.0 (may change in a minor release, recorded in the changelog) | `cache`, `events`, `jobs`, `messaging` and its drivers and codecs, `outbox`, `otel`, `httpclient`, `resilience`, `rpc`, `tenancy`, `secrets/*`, `security/*`, `web/msgpack`, `web/protobuf` |

## Operations built in

- `/healthz`, `/readyz`, `/startupz` probes (readiness uses a reserved
  database connection, so a saturated pool does not fail probes), Prometheus
  `/metrics`, and `/_graft/*` management endpoints (config with provenance,
  beans, routes, log level, pprof) behind a token.
- OpenTelemetry traces, metrics and logs over OTLP (`otel`).
- Operator commands run by the application's own binary in tool mode:
  migrations, jobs, outbox, dead letters, cache, tenants, database console
  (`graft console`).

## How it is verified

| What | Where |
|---|---|
| Generated and reflective paths behave identically | `web/internal/codegentest`, `make generate-check` |
| Response encoders equal `encoding/json` byte for byte | `web/internal/codegentest/responses_test.go` |
| Every framework in the comparison does the same work | `bench/bench_test.go`, `TestFrameworksAgree` |
| WebSocket conformance (Autobahn testsuite, both directions) | `make autobahn` |
| Untrusted-input parsers fuzzed | `make fuzz` |
| Real services: Postgres 15–18, MySQL 8.0–9, Redis (Cluster, Sentinel), Kafka and NATS (clusters), RabbitMQ 4, Keycloak, gRPC through Envoy, Vault, AWS Secrets Manager (Moto), an OTLP collector | `integration/`, `make integration` |
| Chaos: stalled, slow and reset connections; killed services; nodes lost | `integration/chaos_*_test.go`, `integration/outages_test.go` |
| The exported API does not change by accident | `make api-check`, `api/*.txt` |
| Upgrades are checked | `graft upgrade`, `make upgrade-check` |
