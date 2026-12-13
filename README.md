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
  <a href="go.mod"><img src="https://img.shields.io/badge/go-1.27.4%2B-00ADD8?logo=go&logoColor=white" alt="Go 1.27.4+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache%202.0-blue.svg" alt="License: Apache 2.0"></a>
</p>

<p align="center">
  <a href="https://graft.octophyn.com"><strong>Website and documentation: graft.octophyn.com</strong></a>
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

> **Status: pre-1.0 (`v0.3.0`).** Graft is usable for small production
> services today. The v1 API of the core modules is reviewed and frozen in the
> repository, and every integration is tested against the real service it
> talks to. Before `v1.0.0`: an independent security review and a 24-hour soak.
> Read the [production checklist](DevDocs/operations/production.md) first.

## Why Graft

- **Typed endpoints.** The request is a struct; where each value comes from is
  its type (`web.Path[T]`, `web.Query[T]`, `web.Header[T]`, a JSON body).
  Validation rules, docs and examples are declared once, on the fields.
- **One response envelope** for successes and errors, with stable error codes
  clients can match on.
- **Generated code instead of reflection.** `graft generate` writes request
  binders, JSON response encoders and DI wiring; a reflective fallback behaves
  identically, and CI checks that the two agree.
- **Constructor injection by type**, with start and stop in dependency order and
  graceful shutdown.
- **Layered, typed configuration** with profiles, live reload and secrets read
  from a secret manager (`${awssm://prod/db#password}`), rotated without a restart.
- **Production defaults.** No profile means `prod`; endpoints require
  authentication unless opened; a stalled database fails requests fast instead of
  hanging them.
- **Small dependency footprint.** Each integration is its own Go module:
  importing `web` never pulls in Kafka or Redis.

## Quick start

Requires Go 1.27.4 or later.

```bash
go install github.com/Octophyn/graft/cmd/graft@latest
graft new shop                 # or --template grpc | worker | full
cd shop
GRAFT_PROFILE=dev go run .     # http://localhost:8080, API docs at /_graft/docs
```

Then follow the [Quickstart](DevDocs/getting-started/quickstart.md).

## Documentation

Everything is in [`DevDocs/`](DevDocs/README.md), which is also the source of the
documentation website, [graft.octophyn.com](https://graft.octophyn.com):

- **Start:** [Installation](DevDocs/getting-started/installation.md),
  [Quickstart](DevDocs/getting-started/quickstart.md),
  [Project structure](DevDocs/getting-started/project-structure.md),
  [Developer workflow](DevDocs/getting-started/developer-workflow.md).
- **Concepts:** [Architecture](DevDocs/concepts/architecture.md),
  [Modules and DI](DevDocs/concepts/modules-and-di.md),
  [Configuration](DevDocs/concepts/configuration.md),
  [Errors](DevDocs/concepts/errors.md),
  [Code generation](DevDocs/concepts/code-generation.md).
- **Guides:** [Web](DevDocs/web/overview.md), [Data](DevDocs/data/database.md),
  [Security](DevDocs/security/overview.md), [Async](DevDocs/async/messaging.md),
  [Operations](DevDocs/operations/actuator.md), [Testing](DevDocs/testing/testing.md),
  [Migrating from Spring Boot](DevDocs/guides/migrating-from-spring.md).
- **Reference:** [Modules](DevDocs/reference/modules.md),
  [Configuration keys](DevDocs/reference/configuration.md),
  [Error codes](DevDocs/reference/error-codes.md), [CLI](DevDocs/reference/cli.md),
  [Stability](DevDocs/reference/stability.md),
  [Benchmarks](DevDocs/reference/benchmarks.md), [Changelog](CHANGELOG.md),
  and every package on [pkg.go.dev](https://pkg.go.dev/github.com/Octophyn/graft).

## Versions and stability

Modules are versioned and tagged independently, with the directory as the tag
prefix: `v0.3.0` is the core, `web/v0.3.0` the `web` module. Only the core,
`web`, `db`, `actuator`, `security` and `test` will carry the v1 compatibility
promise ([Stability](DevDocs/reference/stability.md)); the other modules may
change in a minor release. [`CHANGELOG.md`](CHANGELOG.md) records every change,
and `graft upgrade` finds and fixes the breaking ones in your code.

## Building from source

The repository is a Go workspace of many modules, so `go test ./...` at the
root covers only the core.

```bash
make bin           # bin/graft, the CLI
make ci            # format, vet, race tests in every module, generated-code
                   # freshness, API and upgrade checks, documentation checks
make docs-update   # regenerate the configuration and error-code reference pages
make integration   # against real services (needs podman and a few GB of memory)
```

## Maintenance

Graft is designed and maintained by a single developer. It is published for
anyone to use under the Apache License, but it is **not open to code
contributions: pull requests are not accepted.** Bug reports and feature
requests are welcome as GitHub issues; security problems go through
[`SECURITY.md`](SECURITY.md), never a public issue.

## License

Apache License 2.0. See [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).
