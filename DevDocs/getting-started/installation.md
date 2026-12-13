# Installation

What you need to build a Graft service, how to install the `graft` CLI and how to add Graft modules to a Go module.

## Requirements

- **Go 1.27.4 or later.** Go 1.27.0 to 1.27.3 carry GO-2026-6859, a remote crash of the HTTP/1 server. Build with the latest patch release of your Go version: patch releases fix vulnerabilities in the standard library.
- Linux or macOS for development. A service builds into one static binary and runs wherever Go does.
- For development databases and brokers (optional): Podman or Docker, used by `graft services up`.

## The `graft` CLI

```bash
go install github.com/Octophyn/graft/cmd/graft@latest
graft version
```

The CLI scaffolds projects, generates code, runs the development loop and inspects or operates a running application. It is not needed at run time: an application is an ordinary Go program. `graft completion bash|zsh|fish` prints shell completion. See the [CLI reference](../reference/cli.md).

## A new project

```bash
graft new shop                   # rest (default) | grpc | worker | full: graft new --list
cd shop
GRAFT_PROFILE=dev go run .       # http://localhost:8080, API docs at /_graft/docs
```

The [Quickstart](quickstart.md) walks through what was generated.

## Adding Graft to an existing module

The core is one module; every integration is a module of its own, added when you need it:

```bash
go get github.com/Octophyn/graft@latest            # graft, config, di, errs
go get github.com/Octophyn/graft/web@latest        # HTTP server and typed endpoints
go get github.com/Octophyn/graft/db@latest         # database, migrations, transactions
go get github.com/Octophyn/graft/actuator@latest   # health, metrics, operations endpoints
```

[Modules](../reference/modules.md) lists them all. Modules are versioned independently (`v0.3.0` for the core, `web/v0.3.0` for `web`), so `go get <module>@latest` takes the newest release of each.

A database driver is yours to import, so you only compile the ones you use:

```go
import (
	_ "github.com/jackc/pgx/v5/stdlib" // Postgres
	_ "modernc.org/sqlite"             // SQLite, pure Go
)
```

## Profiles

An application started without `GRAFT_PROFILE` runs as `prod`: JSON logs, no development tools, management endpoints closed, and `database.migrate: auto` does not migrate. Set `GRAFT_PROFILE=dev` locally; `graft dev` sets it for you. See [Configuration](../concepts/configuration.md#profiles).
