<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset=".github/assets/graft-logo-dark.png">
    <img src=".github/assets/graft-logo.png" alt="Graft logo" width="160" height="160">
  </picture>
</p>

<h1 align="center">Graft</h1>

<p align="center">
A modular application framework for Go services: the coherence of Spring Boot,
without runtime reflection on the hot path.
</p>

<p align="center">
  <a href="https://pkg.go.dev/github.com/Octophyn/graft"><img src="https://pkg.go.dev/badge/github.com/Octophyn/graft.svg" alt="Go Reference"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue.svg" alt="License: Apache 2.0"></a>
</p>

You assemble an application from **modules**. A module is a named bundle of
constructors, wiring and lifecycle hooks; nothing is discovered by scanning or
annotations, so what runs is exactly what you listed.

```go
func main() {
	graft.Run(
		graft.Name("shop"),
		db.Module(),       // connected and migrated before the server starts
		web.Module(),      // HTTP server, typed endpoints, API docs
		security.Module(), // authentication; deny by default
		actuator.Module(), // /healthz, /readyz, /metrics
		OrdersModule(),    // your own code
	)
}
```

> **Status: pre-1.0 (`v0.2.0`).** Graft is usable for small production
> services today. Every module is released and versioned on its own (all at
> `v0.2.0`; see [Versions](#versions)). The v1 API of the core modules is
> reviewed and frozen in the repository (see [Stability](#stability)), and every
> integration is tested against the real service it talks to (see
> [How it is tested](#how-it-is-tested)). Before `v1.0.0`: an independent
> security review and a 24-hour soak. Read [Before production](#before-production)
> first.

**See it in numbers:**
- [Benchmarks](BENCHMARKS.md): against `net/http`, chi, Gin, Echo and Fiber,
  with the method and every limit stated.
- [Developer experience](DEVELOPER_EXPERIENCE.md): from `graft new` to
  production, with real output and timings.
- [Architecture](ARCHITECTURE.md): how it is built and where each claim is
  proven by a test.

## Why Graft

- **Typed endpoints.** The request is a struct; where each value comes from is
  its type (`web.Path[T]`, `web.Query[T]`, `web.Header[T]`, `web.Cookie[T]`, a
  JSON body). Validation rules, docs and examples are declared once, on the
  fields, and drive validation, the API docs and the client contract together.
- **One response envelope.** Successes and errors share one JSON shape, and
  errors carry stable codes (`errs.NotFound("ORDER_NOT_FOUND", ...)`).
- **Generated code instead of reflection.** `graft generate` writes typed
  request binders, JSON response encoders and DI wiring. A reflective fallback
  behaves identically (the encoders write the same bytes as `encoding/json`),
  and CI checks that the two agree.
- **Constructor injection by type**, with start/stop in dependency order and
  graceful shutdown. A component opts in by implementing `Start`, `Stop` or `Run`.
- **Layered configuration** (YAML, profiles, environment, flags), bound to
  structs with defaults and validation, reloadable live, with the source of each
  value shown by the actuator. Secrets come from a secret manager or a mounted
  file by reference (`${awssm://prod/db#password}`, `${file:///run/secrets/jwt}`),
  are never shown, and rotate without a restart (new database, Kafka, NATS and
  Redis connections, the JWT secret and the actuator token follow).
- **Production defaults.** No profile means `prod`. Endpoints require
  authentication unless opened. A request that cannot get a database connection
  fails fast with a retryable 503, instead of hanging.
- **Small dependency footprint.** Each integration is its own Go module:
  importing `web` never pulls in Kafka or Redis.

## Modules

Every import path starts with `github.com/Octophyn/graft`.

| Module | What it does | Stability |
|---|---|---|
| core (`graft`, `config`, `di`, `errs`) | Modules, DI, lifecycle, configuration, errors, logging, tracing | **v1** |
| `web` | HTTP server, typed endpoints, validation, middleware, SSE, WebSocket, API docs | **v1** |
| `db` | `database/sql` pool, migrations, transactions, repositories; Postgres, MySQL, SQLite. `db/lock` (experimental): distributed locks and leader election on the same database | **v1** |
| `actuator` | Health, readiness, Prometheus metrics, operations endpoints | **v1** |
| `security` | Authentication (JWT, OIDC, API keys, OAuth2 login, passkeys), authorization, CSRF, CORS, rate limits | **v1** |
| `test` | In-process app testing helpers | **v1** |
| `web/msgpack`, `web/protobuf` | MessagePack and protobuf request and response bodies, negotiated next to JSON | pre-1.0 |
| `cache` (+ `cache/redis`) | Typed caches in memory or Redis (single server, Cluster, Sentinel), with a circuit breaker for the backend | pre-1.0 |
| `events` | In-process typed events: synchronous, async, or after the transaction commits | pre-1.0 |
| `jobs` | Durable background jobs, batches and a distributed scheduler on Postgres, MySQL 8.0.1+ or SQLite | pre-1.0 |
| `messaging` (+ `kafka`, `nats`, `rabbitmq`, `sqs`; codecs `protobuf`, `avro`) | Publish and consume on Kafka, NATS JetStream, RabbitMQ or Amazon SNS/SQS with retries and dead-lettering; JSON, protobuf or Avro payloads (with a schema registry) | pre-1.0 |
| `outbox` | Publish events atomically with database writes; inbox for exactly-once effects | pre-1.0 |
| `otel` | OpenTelemetry traces, metrics and logs over OTLP | pre-1.0 |
| `httpclient`, `resilience` (+ `resilience/shed`) | Outbound HTTP with retries, circuit breakers, bulkheads, rate limiters, adaptive load shedding | pre-1.0 |
| `rpc` | gRPC server with health, reflection and the same security | pre-1.0 |
| `tenancy` | Tenant resolution, per-tenant settings and a database per tenant | pre-1.0 |
| `secrets/aws`, `secrets/gcp`, `secrets/azure`, `secrets/vault` | Configuration values from AWS Secrets Manager, GCP Secret Manager, Azure Key Vault and HashiCorp Vault (`${awssm://...}`), refreshed and rotated while the application runs; `${file://...}` is built in | pre-1.0 |
| `security/oauth2`, `security/webauthn`, `security/authserver`, `security/passwordx` | OAuth2/OIDC login (code + PKCE) and client, passkeys, a minimal authorization server, bcrypt and Argon2id | pre-1.0 |

## Quick start

Requires Go 1.27.4 or later (1.27.0-1.27.3 have GO-2026-6859, a remote crash of the HTTP/1 server); use the latest 1.27.x (or newer) release, which carries the standard library's security fixes.

```bash
go install github.com/Octophyn/graft/cmd/graft@latest
graft new shop                # or --template grpc | worker | full (graft new --list)
cd shop
GRAFT_PROFILE=dev go run .                 # http://localhost:8080
```

Add modules with `go get github.com/Octophyn/graft/db@latest`. To work against a
checkout of this repository instead, use `make bin && bin/graft new shop --replace "$PWD"`.

Open `http://localhost:8080/_graft/docs` for the generated API docs. During
development, `graft dev` rebuilds and restarts on every change.

A feature module, from the generated project:

```go
type GreetReq struct {
	Name web.Path[string]
}

func (r *GreetReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.Name).MinLen(1).MaxLen(40).Doc("Who to greet").Example("ada")}
}

type Greeting struct {
	Message string `json:"message"`
}

func Module() graft.Module {
	return graft.NewModule("hello",
		graft.Provide(NewGreeter, NewHandlers),
		web.Routes("/api/v1", func(api *web.Router, h *Handlers) {
			web.Get(api, "/hello/{name}", web.Handle(h.Greet, web.Name("greet"), web.Summary("Greet someone")))
		}),
	)
}
```

**Profiles.** An app started without `GRAFT_PROFILE` runs with production
settings: JSON logs, no dev tools, management endpoints closed, and
`database.migrate: auto` does not migrate. Use `GRAFT_PROFILE=dev` locally.

## Connecting to your infrastructure

Each backend is chosen and tuned in configuration, and anything configuration
cannot express is added in code on top of it.

| Backend | From configuration | In code |
|---|---|---|
| Postgres, MySQL 8.0+, SQLite | driver and DSN (TLS through the DSN), pool sizes, timeouts, migrations, several named datasources | `db.WithConnector`: your own `driver.Connector`, for cloud IAM sign-in (AWS RDS, Cloud SQL, Azure), rotating passwords, a private CA for MySQL, a custom dialer |
| Kafka | TLS and mutual TLS; SASL PLAIN, SCRAM-SHA-256/512, OAUTHBEARER (client-credentials tokens, renewed), AWS MSK IAM | `kafka.DriverWith` or `kafka.OptionsFromSection`: any franz-go option or SASL mechanism (Kerberos, the AWS SDK's credentials) |
| NATS JetStream | TLS and mutual TLS; user and password, token, `.creds` file, NKey seed | `nats.DriverWith` or `nats.OptionsFromSection`: any nats.go option |
| RabbitMQ 4 | quorum queues, publisher confirms; TLS and mutual TLS; user and password (rotated live) | `rabbitmq.DriverWith` or `rabbitmq.OptionsFromSection` |
| Amazon SNS + SQS | FIFO topics and queues, KMS / SSE-SQS encryption by default, queue policies scoped to the topic; the default AWS credential chain, an assumed role | `sqs.DriverWith` or `sqs.OptionsFromSection` (`Options.AWS`) |
| Redis | single server, Cluster, Sentinel; ACL user and password; TLS and mutual TLS | `redis.DriverWith`: a credentials provider, a dialer, or a client you built |

```yaml
messaging:
  driver: kafka
  kafka:
    brokers: [kafka-1:9093, kafka-2:9093]
    tls: true
    sasl_mechanism: OAUTHBEARER
    sasl_oauth_token_url: https://idp.example.com/realms/prod/protocol/openid-connect/token
    sasl_oauth_client_id: billing
    sasl_oauth_client_secret: ${KAFKA_CLIENT_SECRET}
```

## Documentation

- [`ARCHITECTURE.md`](ARCHITECTURE.md): the design, the request path, generated
  code and how each part is verified.
- [`BENCHMARKS.md`](BENCHMARKS.md): performance against other Go frameworks,
  and how to reproduce it.
- [`DEVELOPER_EXPERIENCE.md`](DEVELOPER_EXPERIENCE.md): building, testing,
  shipping and operating a service, with real output.
- [`MIGRATING_FROM_SPRING.md`](MIGRATING_FROM_SPRING.md): Spring Boot concepts
  mapped to Graft.
- [`STABILITY.md`](STABILITY.md): what the compatibility promise covers.
- [`SECURITY.md`](SECURITY.md): reporting a vulnerability, and what has been
  reviewed.
- API reference: every package on
  [pkg.go.dev](https://pkg.go.dev/github.com/Octophyn/graft); the CLI's own
  reference is `graft help`.
- [`CHANGELOG.md`](CHANGELOG.md): changes in each release. `graft upgrade` finds
  the breaking ones in your code, and `--fix` applies the mechanical ones.

## Versions

Modules are versioned and tagged independently, with the directory as the tag
prefix: `v0.2.0` is the core, `web/v0.2.0` the `web` module,
`messaging/kafka/v0.2.0` the Kafka driver. A release covers only the modules
that changed, so the versions of different modules differ; `go get
github.com/Octophyn/graft/<module>@latest` takes the newest of each. Below
`v1.0.0` no compatibility is promised; see [`CHANGELOG.md`](CHANGELOG.md) for
what each release changed.

## Stability

Only the core, `web`, `db`, `actuator`, `security` and `test` carry the v1
compatibility promise ([`STABILITY.md`](STABILITY.md)). Their exported API is
recorded in `api/*.txt`, and CI fails on any incompatible change. The other
modules are pre-1.0 and may change in a minor release. A declaration whose doc
comment starts a paragraph with `Internal:` or `Experimental:` is outside the
promise.

## The `graft` CLI

For an application, the `graft` CLI is the toolkit (`graft help` lists
everything):

- **Develop:** `graft new`, `graft dev` (live reload and a dev UI),
  `graft generate`, `graft test`, `graft run`, `graft call`, `graft mock`,
  `graft services up` (the development databases and brokers, in containers).
- **Check and ship:** `graft check` is the CI gate (format, vet, lint,
  generated code, race tests, vulnerabilities, production-readiness checks);
  `graft build` the release build (`--image` for the container); `graft sbom`,
  `graft licenses check`, `graft security check`, `graft export openapi` and
  `graft export asyncapi`, `graft docs diff` for breaking API changes.
- **Inspect:** `graft routes`, `graft graph`, `graft config
  validate|show|explain`, `graft doctor --profile prod`, `graft health`,
  `graft diagnose` (errors, latency, saturation and backlogs of a running
  instance, with a suggestion for each).
- **Operate:** `graft migrate ...`, `graft jobs`, `graft outbox`,
  `graft messaging dlq`, `graft cache`, `graft tenants`, `graft db`,
  `graft logs level` and `graft tool <name>` (your application's own commands)
  inspect and repair a running system through the application's binary, one at
  a time or at the `graft console` prompt.
- **Upgrade:** `graft upgrade` reports what a new Graft version changes in
  your code, and `--fix` applies the mechanical rewrites.

## Before production

Graft's defaults are production defaults, but a few things are still yours to
provide:

- **Terminate TLS at a proxy or load balancer** in front of the service, and
  set rate and connection limits there too (the app caps connections at
  `server.max_connections`, 10,000 by default; `server.hsts` is off by
  default). Rate limits in `security` are per instance.
- **Use Postgres or MySQL** for more than one instance; SQLite is for a single
  instance at low write load.
- **Pin your versions.** Modules below `v1.0.0` may change in a minor release;
  read [`CHANGELOG.md`](CHANGELOG.md) and run `graft upgrade` when you move.
- **No independent security review yet.** The security design was reviewed by
  its author ([`SECURITY.md`](SECURITY.md)). Before you put Graft in front of
  sensitive data, review the parts you use.
- **Run `graft doctor --profile prod` and `graft security check`** before the
  first deploy: they report development settings left in production.

## How it is tested

- Race tests in every module; the generated and reflective paths compared
  request by request; the exported API of the v1 modules checked against
  recorded baselines; what clients see (statuses, headers, the envelope, the
  error codes) checked against a golden file.
- Every integration against the real service: Postgres 15–18, MySQL 8.0–9,
  Redis (single, TLS, Cluster, Sentinel), Kafka and NATS (single nodes and
  3-node clusters), RabbitMQ 4, an OpenTelemetry collector, Keycloak, gRPC
  through Envoy, Vault and AWS Secrets Manager (through Moto). TLS and every
  authentication mode, databases and brokers killed under load, a cluster
  losing a node, chaos (stalled, slow and reset connections through
  Toxiproxy), tenant isolation, dead-lettering and de-duplication under
  redelivery.
- Fuzzing of the parsers that face untrusted input, the Autobahn WebSocket
  suite, `govulncheck` over every module, and allocation and timing budgets
  ([`BENCHMARKS.md`](BENCHMARKS.md)).

## Building from source

The repository is a Go workspace of many modules, so `go test ./...` at the
root covers only the core.

```bash
make bin           # bin/graft, the CLI
make ci            # format, vet, race tests in every module, generated-code
                   # freshness, API and upgrade checks, doc lint
make integration   # against the real services (needs podman and a few GB of memory)
```

## Maintenance

Graft is designed and maintained by a single developer. It is published for
anyone to use under the Apache License, but it is **not open to code
contributions: pull requests are not accepted.** Bug reports and feature
requests are welcome as GitHub issues; security problems go through
[`SECURITY.md`](SECURITY.md), never a public issue.

## Security

Report vulnerabilities privately, as described in [`SECURITY.md`](SECURITY.md).
Do not open a public issue.

## License

Apache License 2.0. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
