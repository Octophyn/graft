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
  <a href="https://goreportcard.com/report/github.com/Octophyn/graft"><img src="https://goreportcard.com/badge/github.com/Octophyn/graft" alt="Go Report Card"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/Octophyn/graft" alt="Go version"></a>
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

> **Status: pre-release.** Nothing is tagged yet. The v1 API of the core
> modules is reviewed and frozen in the repository (see [Stability](#stability)),
> but the first release, an independent security review and a long soak on
> Postgres are still to come.

## Why Graft

- **Typed endpoints.** The request is a struct; where each value comes from is
  its type (`web.Path[T]`, `web.Query[T]`, `web.Header[T]`, `web.Cookie[T]`, a
  JSON body). Validation rules, docs and examples are declared once, on the
  fields, and drive validation, the API docs and the client contract together.
- **One response envelope.** Successes and errors share one JSON shape, and
  errors carry stable codes (`errs.NotFound("ORDER_NOT_FOUND", ...)`).
- **Generated code instead of reflection.** `graft generate` writes typed
  request binders and DI wiring. A reflective fallback behaves identically, and
  CI checks that the two agree.
- **Constructor injection by type**, with start/stop in dependency order and
  graceful shutdown. A component opts in by implementing `Start`, `Stop` or `Run`.
- **Layered configuration** (YAML, profiles, environment, flags), bound to
  structs with defaults and validation, reloadable live, with the source of each
  value shown by the actuator.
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
| `db` | `database/sql` pool, migrations, transactions, repositories; Postgres, MySQL, SQLite | **v1** |
| `actuator` | Health, readiness, Prometheus metrics, operations endpoints | **v1** |
| `security` | Authentication (JWT, OIDC, API keys, OAuth2 login, passkeys), authorization, CSRF, CORS, rate limits | **v1** |
| `test` | In-process app testing helpers | **v1** |
| `cache` (+ `cache/redis`) | Typed caches, memory or Redis, with a circuit breaker for the backend | pre-1.0 |
| `jobs` | Durable background jobs and a distributed scheduler on your database | pre-1.0 |
| `messaging` (+ `kafka`, `nats`) | Publish and consume with retries and dead-lettering | pre-1.0 |
| `outbox` | Publish events atomically with database writes; inbox for exactly-once effects | pre-1.0 |
| `otel` | OpenTelemetry traces and metrics | pre-1.0 |
| `httpclient`, `resilience` | Outbound HTTP with retries, circuit breakers, bulkheads, rate limiters | pre-1.0 |
| `rpc` | gRPC server with health, reflection and the same security | pre-1.0 |
| `tenancy` | Tenant resolution, per-tenant settings and databases | pre-1.0 |

## Quick start

Requires Go 1.27 or later.

Until the first release is tagged, build the CLI from a checkout:

```bash
git clone https://github.com/Octophyn/graft && cd graft
make bin                                   # builds bin/graft
bin/graft new shop --replace "$PWD"        # point the new app at this checkout
cd shop
GRAFT_PROFILE=dev go run .                 # http://localhost:8080
```

After the first release this becomes
`go install github.com/Octophyn/graft/cmd/graft@latest` and `graft new shop`.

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

## Documentation

- [`MIGRATING_FROM_SPRING.md`](MIGRATING_FROM_SPRING.md): Spring Boot concepts
  mapped to Graft.
- [`CHANGELOG.md`](CHANGELOG.md): changes in each release. `graft upgrade` finds
  the breaking ones in your code, and `--fix` applies the mechanical ones.

## Stability

Only the core, `web`, `db`, `actuator`, `security` and `test` carry the v1
compatibility promise ([`STABILITY.md`](STABILITY.md)). Their exported API is
recorded in `api/*.txt`, and CI fails on any incompatible change. The other
modules are pre-1.0 and may change in a minor release. A declaration whose doc
comment starts a paragraph with `Internal:` or `Experimental:` is outside the
promise.

## Development

The repository is a Go workspace of many modules, so `go test ./...` at the root
covers only the core.

```bash
make ci            # what CI runs: format, vet, race tests in every module,
                   # generated-code freshness, API and upgrade checks, doc lint
make test          # race tests in every module, then allocation budgets
make integration   # against real Postgres, MySQL, Redis, Kafka, NATS, an OTLP
                   # collector and Keycloak, started with podman
make fuzz          # fuzz the parsers of untrusted input
```

Run a single test from its module: `cd web && go test -race -run TestName ./...`.

## Security

Report vulnerabilities privately, as described in [`SECURITY.md`](SECURITY.md).
Do not open a public issue.

## License

Apache License 2.0. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
