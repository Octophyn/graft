# Modules

Every Graft module, what it does, its stability and its guide.

Every import path starts with `github.com/Octophyn/graft`. Each row is its own Go module, versioned and tagged on its own (`web/v0.2.0`), so you add only what you use and an application that does not use Kafka does not compile Kafka.

**Stability**: **v1** modules carry the [compatibility promise](stability.md); **pre-1.0** modules may change in a minor release, with every change in the changelog.

## Core and web

| Module | What it does | Stability | Guide |
|---|---|---|---|
| `github.com/Octophyn/graft` | The core: packages `graft` (modules, lifecycle, logging, tracing), `config`, `di`, `errs`, `tracetest` | v1 | [Modules and DI](../concepts/modules-and-di.md) |
| `web` | HTTP server, typed endpoints, validation, middleware, SSE, WebSocket (`web/ws`), Graft Docs | v1 | [Web](../web/overview.md) |
| `web/msgpack` | MessagePack request and response bodies, negotiated next to JSON | pre-1.0 | [Responses](../web/responses.md#messagepack-and-protobuf) |
| `web/protobuf` | Protocol Buffers request and response bodies | pre-1.0 | [Responses](../web/responses.md#messagepack-and-protobuf) |
| `actuator` | Health probes, Prometheus metrics, management endpoints, dev UI | v1 | [Actuator](../operations/actuator.md) |
| `test` | In-process application tests, contract checks, factories | v1 | [Testing](../testing/testing.md) |

## Data

| Module | What it does | Stability | Guide |
|---|---|---|---|
| `db` | `database/sql` pool, migrations, transactions, repositories, named queries; Postgres, MySQL, SQLite. Packages `db/dbtest` (test databases) and `db/lock` (distributed locks, leader election; experimental) | v1 | [Database](../data/database.md) |
| `cache` | Typed caches in memory, two-tier or remote, with stampede protection | pre-1.0 | [Cache](../data/cache.md) |
| `cache/redis` | Redis backend: single server, Cluster, Sentinel, TLS | pre-1.0 | [Cache](../data/cache.md) |
| `tenancy` | Tenant resolution, per-tenant settings, a database per tenant | pre-1.0 | [Multi-tenancy](../data/tenancy.md) |

## Security

| Module | What it does | Stability | Guide |
|---|---|---|---|
| `security` | Authentication (JWT, OIDC, API keys, basic, sessions), authorization, CORS, CSRF, rate limits, audit | v1 | [Security](../security/overview.md) |
| `security/oauth2` | OAuth2 and OpenID Connect login (authorization code with PKCE) and client credentials | pre-1.0 | [Identity providers](../security/identity-providers.md) |
| `security/webauthn` | Passkeys | pre-1.0 | [Identity providers](../security/identity-providers.md) |
| `security/authserver` | A minimal OAuth 2.0 authorization server | pre-1.0 | [Identity providers](../security/identity-providers.md) |
| `security/passwordx` | bcrypt and Argon2id password hashing | pre-1.0 | [Authentication](../security/authentication.md) |
| `secrets/aws` | Configuration values from AWS Secrets Manager (`${awssm://...}`) | pre-1.0 | [Secrets](../security/secrets.md) |
| `secrets/gcp` | Configuration values from GCP Secret Manager (`${gcpsm://...}`) | pre-1.0 | [Secrets](../security/secrets.md) |
| `secrets/azure` | Configuration values from Azure Key Vault (`${azkv://...}`) | pre-1.0 | [Secrets](../security/secrets.md) |
| `secrets/vault` | Configuration values from HashiCorp Vault (`${vault://...}`) | pre-1.0 | [Secrets](../security/secrets.md) |

## Async

| Module | What it does | Stability | Guide |
|---|---|---|---|
| `events` | In-process typed events: synchronous, asynchronous or after commit | pre-1.0 | [Events](../async/events.md) |
| `jobs` | Durable background jobs, batches and a distributed scheduler in your database | pre-1.0 | [Jobs](../async/jobs.md) |
| `messaging` | Typed topics, consumers, retries, dead letters; an in-memory broker | pre-1.0 | [Messaging](../async/messaging.md) |
| `messaging/kafka` | Kafka driver | pre-1.0 | [Messaging drivers](../async/messaging-drivers.md#kafka) |
| `messaging/nats` | NATS JetStream driver | pre-1.0 | [Messaging drivers](../async/messaging-drivers.md#nats-jetstream) |
| `messaging/rabbitmq` | RabbitMQ 4 driver | pre-1.0 | [Messaging drivers](../async/messaging-drivers.md#rabbitmq) |
| `messaging/sqs` | Amazon SNS and SQS driver | pre-1.0 | [Messaging drivers](../async/messaging-drivers.md#amazon-sns-and-sqs) |
| `messaging/protobuf` | Protocol Buffers message codec | pre-1.0 | [Messaging](../async/messaging.md#payload-formats) |
| `messaging/avro` | Avro message codec with a Confluent-compatible schema registry | pre-1.0 | [Messaging](../async/messaging.md#payload-formats) |
| `outbox` | Transactional outbox and idempotent inbox | pre-1.0 | [Outbox](../async/outbox.md) |

## Operations

| Module | What it does | Stability | Guide |
|---|---|---|---|
| `otel` | OpenTelemetry traces, metrics and logs over OTLP | pre-1.0 | [Observability](../operations/observability.md) |
| `resilience` | Retries, timeouts, circuit breakers, bulkheads, rate limiters, adaptive concurrency, hedging | pre-1.0 | [Resilience](../operations/resilience.md) |
| `resilience/shed` | Adaptive load shedding of incoming requests | pre-1.0 | [Resilience](../operations/resilience.md#load-shedding) |
| `httpclient` | Outbound HTTP with retries, budgets, breakers, tracing and an SSRF guard | pre-1.0 | [HTTP client](../operations/http-client.md) |
| `rpc` | gRPC server and client with the same security, errors and docs as HTTP | pre-1.0 | [gRPC](../operations/grpc.md) |

## Tooling

`cmd/graft`, the CLI, is part of the core module: `go install github.com/Octophyn/graft/cmd/graft@latest`. See [CLI](cli.md).
