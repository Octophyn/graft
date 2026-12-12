# Graft documentation

Graft is a modular application framework for Go services: the coherence of Spring Boot, without runtime reflection on the hot path. You assemble an application from modules, and what runs is exactly what you listed.

```go
func main() {
	graft.Run(
		graft.Name("shop"),
		db.Module(),       // before web.Module(): connected and migrated before serving
		web.Module(),
		security.Module(),
		actuator.Module(),
		OrdersModule(),    // your own module
	)
}
```

## Start here

| | |
|---|---|
| [Installation](getting-started/installation.md) | Go version, the `graft` CLI, adding modules |
| [Quickstart](getting-started/quickstart.md) | A service with an endpoint, a database and tests, step by step |
| [Project structure](getting-started/project-structure.md) | Module order and four ways to lay out a service |
| [Developer workflow](getting-started/developer-workflow.md) | From `graft new` to production, with real output |

## Concepts

- [Architecture](concepts/architecture.md): how the pieces fit, the request path, how each claim is verified.
- [Modules and dependency injection](concepts/modules-and-di.md): modules, providers, lifecycle, conditions, overrides.
- [Configuration](concepts/configuration.md): layers, profiles, typed binding, live reload, secrets.
- [Errors](concepts/errors.md): stable error codes and how they reach clients.
- [Code generation](concepts/code-generation.md): what `graft generate` writes and the reflective fallback.

## Guides by area

| Area | Guides |
|---|---|
| Web | [Overview](web/overview.md), [Routing](web/routing.md), [Requests](web/requests.md), [Responses](web/responses.md), [Streaming](web/streaming.md), [API docs](web/api-docs.md), [Caching and ETags](web/caching.md), [Rate limits](web/rate-limits.md), [Static files](web/static-files.md), [Versioning](web/versioning.md) |
| Data | [Database](data/database.md), [Migrations](data/migrations.md), [Repositories and queries](data/repositories-and-queries.md), [Transactions](data/transactions.md), [Locks](data/locks.md), [Cache](data/cache.md), [Backends](data/backends.md), [Multi-tenancy](data/tenancy.md) |
| Security | [Overview](security/overview.md), [Authentication](security/authentication.md), [Sessions and CSRF](security/sessions-and-csrf.md), [Identity providers](security/identity-providers.md), [Audit and lockout](security/audit-and-lockout.md), [Secrets](security/secrets.md), [Security model](security/security-model.md) |
| Async | [Events](async/events.md), [Jobs](async/jobs.md), [Messaging](async/messaging.md), [Messaging drivers](async/messaging-drivers.md), [Outbox](async/outbox.md) |
| Operations | [Actuator](operations/actuator.md), [Observability](operations/observability.md), [Resilience](operations/resilience.md), [HTTP client](operations/http-client.md), [gRPC](operations/grpc.md), [Production checklist](operations/production.md) |
| Testing | [Testing](testing/testing.md) |

## Reference

- [Modules](reference/modules.md): every module, its import path and stability.
- [Configuration keys](reference/configuration.md) and [error codes](reference/error-codes.md), generated from the source.
- [CLI](reference/cli.md): every `graft` command.
- [Stability](reference/stability.md): what the compatibility promise covers.
- [Benchmarks](reference/benchmarks.md): performance against other Go frameworks.
- [Changelog](../CHANGELOG.md).
- API documentation of every package: [pkg.go.dev](https://pkg.go.dev/github.com/Octophyn/graft).

## Guides

- [Migrating from Spring Boot](guides/migrating-from-spring.md), and from Gin, Echo or chi.
- [Upgrading Graft](guides/upgrading.md).

## Conventions used in these docs

- Code samples leave out imports unless the import is the point.
- `Req` and `Res` are the request and response types of an endpoint.
- A "config section" is the YAML key a module reads (`server`, `database`, ...). Any key can be set in `config.yaml`, `config-<profile>.yaml`, `.env`, an environment variable (`<APP>_<SECTION>_<KEY>`) or a flag (`--section.key=value`); see [Configuration](concepts/configuration.md).
- Every import path starts with `github.com/Octophyn/graft`. Each module is its own Go module, so importing `web` never pulls in Kafka or Redis.
- **Pre-1.0** marks a module outside the v1 compatibility promise: it may change in a minor release ([Stability](reference/stability.md)).
