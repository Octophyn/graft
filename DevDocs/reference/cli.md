# CLI

The `graft` command: scaffolding, code generation, the development loop, checks, builds, inspection and operation of a running application. `graft help` lists every command.

Build it with `make bin` (writes `bin/graft`) or `go build ./cmd/graft`.

| Command | Purpose |
|---|---|
| `graft new <name> [--template rest\|grpc\|worker\|full] [--module path] [--replace path]` | Scaffold a service from a template (`graft new --list`): `rest` (a public endpoint, notes in a database with embedded migrations, writes behind an API key), `grpc` (a typed gRPC service), `worker` (a scheduled durable job and an exactly-once consumer), `full` (all). Each has tests, dev and prod configs and a Dockerfile; `make template-check` keeps them building. `--replace` points `go.mod` at a local checkout of Graft. |
| `graft generate [dir...] [--no-wire-check]` | Write `graft_gen.go`: request binders, JSON response encoders (the same bytes as `encoding/json`, about a third off a request), typed constructor adapters, doc text. Also checks wiring it can see (an app type nobody provides, a cycle) with `file:line` errors. Run it on the whole app. |
| `graft generate --check` | Fail if generated files are stale (CI). |
| `graft dev [pkg] [--env K=V] [--watch dir] [--no-generate] [-- app args]` | Run and restart on change; only swaps the process if the build succeeds. Dev UI at `/_graft/`. |
| `graft doctor [pkg] [--profile prod] [--fail-on warning\|error\|none]` | Build the app without starting it; report wiring, config provenance, API health (e.g. mutating endpoints with no `Auth` while the default access is open) and production readiness (below). |
| `graft docs account <username>` | Print a `username:hash` entry for `server.docs.secure.accounts`; the password is read from standard input. |
| `graft docs diff <old> <new> [--fail-on breaking\|warning\|none]` | Compare descriptors; fails CI on breaking changes. |
| `graft api snapshot\|check\|diff` | The exported Go API of a module and a check against a baseline (how this repo's `api/*.txt` work). |
| `graft migrate new <name>` / `lint` | Scaffold the next numbered migration pair; check migration files without a database (CI). |
| `graft migrate up\|down\|status\|check\|resolve\|accept-schema [--bin ./app] [--profile p] [--datasource n]` | Run migrations, or check the database against them, through the application in tool mode. Details: [Migrations](../data/migrations.md). |
| `graft upgrade [dir...] [--fix] [--format text\|json\|github] [--fail-on error\|warning\|none]` | Report (and with `--fix`, rewrite) what moving to this Graft version breaks. `github` (the default under GitHub Actions) reports each finding as an annotation with its real severity. |

`doctor`, `generate` (for the API docs) and `upgrade` run the app in *tool mode*: fully wired,
never started, no port opened. `Invoke` functions still run, so keep side
effects out of them.

## Environment

| Variable | Effect |
|---|---|
| `GRAFT_PROFILE` | The profile; without it an application runs as `prod` (`graft dev` sets `dev`) |
| `GRAFT_DEV=1` | Readable colored logs and the dev UI; set by `graft dev`; refused in prod |
| `GRAFT_NO_CODEGEN=1` | Force reflective binding and wiring |
| `GRAFT_BUILD_DOCS` | Set by the CLI when it asks the app for artifacts |
| `GRAFT_TOOL` | `"<command> [args]"`: run an operator command (`migrate up`, ...) and exit, nothing started. `graft migrate` sets it; a deploy step can set it on the binary |

## Typical loops

```bash
# develop
graft dev

# before committing
graft generate && go vet ./... && go test -race ./...

# in CI
graft generate --check
graft doctor --fail-on error
curl -s localhost:8080/_graft/docs/api.json > new.json && graft docs diff api.baseline.json new.json   # docs enabled in that run
graft upgrade --fail-on error
```

## Production-readiness checks (`graft doctor`)

Doctor reads the resolved configuration and reports risky settings. In the `prod` profile they are warnings or errors; in any other profile the same findings are only `info`, so developers are not nagged. `graft doctor --profile prod` shows what production would report (it runs the app in tool mode with `GRAFT_PROFILE=prod`, so `config-prod.yaml` and the prod defaults apply). Use `--fail-on warning` to gate a release.

| Area | Finding | Level in prod |
|---|---|---|
| Security | `security.default_access: public` | warning |
| | `jwt.allow_any_audience`, `jwt.require_expiry: false` | warning |
| | `jwt.allow_insecure_jwks`; CORS `*` with credentials | error |
| | CORS `*`; rate limiting off | warning |
| | a secret's value written in a YAML file (a `${VAR}` reference is fine) | error |
| Management | `/metrics` and health details on the public port with no `actuator.token` | warning |
| | `actuator.sensitive: on` without a token; `actuator.devtools: on` | error |
| Server | zero read/write/idle timeout; unbounded body size | warning |
| | no `shutdown_delay` (load balancers) | info |
| Database | unbounded pool; `migrate: on` on every replica (use a deploy step and `check`); SQLite | warning |
| Messaging, cache | in-memory broker; in-process cache across replicas | warning / info |
| Telemetry | tracing with no exporter; plaintext OTLP; sample ratio 1 | info / warning |
| Outbox, jobs | `outbox.require_transaction: false`; a short job lease | warning / info |

The mutating-endpoint check ("declares no `Auth`") only fires when nothing requires a login by default, that is `security.default_access: public` or no security module.

## Production toolkit

| Command | What it does |
|---|---|
| `graft run [pkg] [--profile p] [-- args]` | Run once (no watching); the profile is the app's default (prod) unless given |
| `graft build [pkg] [--out f] [--os/--arch] [--skip-check] [--offline] [--image] [--tag t] [--push]` | `graft check`, then `CGO_ENABLED=0 go build -trimpath -ldflags=-s -w` to `bin/<module>`; Go records versions and the VCS revision (`go version -m`). `--image` builds the Dockerfile with podman or docker |
| `graft check [pkg] [--profile prod] [--skip a,b] [--offline] [--fail-fast]` | fmt, vet, lint, generate --check, test -race, vuln, doctor --profile, upgrade, arch (with a `graft.arch.yaml`); every step runs and a summary follows. The doctor step builds the app with the profile's config, so CI provides that profile's environment or checks another profile |
| `graft test [pkgs] [--no-race] [--cover] [--min-coverage N] [-- go test flags]` | `go test -race -count=1`, total coverage and a floor |
| `graft fmt [--check]`, `graft vet`, `graft vuln` | gofmt, go vet, govulncheck (from PATH or `go run ...@latest`) |
| `graft lint [--fail-on warning\|none]` | `sql-concat` (a query built with `+` or `fmt.Sprintf` from values; placeholders and quoted identifiers are fine) and `background-context` (`context.Background()`/`TODO()` where a ctx is in scope). `// graft:ignore <rule>` on or above the line silences one |
| `graft config validate\|show\|explain <key> [--profile p] [--prefix s] [--json]` | The configuration as the profile binds it, without starting; secrets masked. Secret references are fetched, so a prod check needs the application's identity |
| `graft mock [pkg] [--descriptor graft.api.json] [--addr 127.0.0.1:8081] [--latency 50ms\|50ms-300ms] [--fault-rate 0.1] [--seed n] [--cors]` | Serves the API from its description alone, for front-end work before (or without) the backend: each endpoint answers its success response in the real envelope, built from the response type's documented examples and enums (a field named like a path parameter echoes it). `X-Mock-Error: CODE` returns that declared error with its status; `--latency` and `--fault-rate` (503s) exercise loading and error states; `GET /__mock` lists the endpoints. SSE and WebSocket endpoints are not mocked. Binds to localhost; `--cors` allows any origin (development only) |
| `graft graph [pkg] [--format text\|dot\|mermaid\|json] [--focus Type] [--out file] [--profile dev]` | The dependency graph of the components, as the container wires them at startup (without starting the app); lifecycle components are marked. `--format dot \| dot -Tsvg > graph.svg` for Graphviz, `mermaid` to paste into Markdown; `--focus Orders` keeps that component with everything it depends on and everything that depends on it |
| `graft export openapi [pkg] [--out openapi.json] [--version 3.0\|3.1] [--profile dev] [--check]` | The OpenAPI document the docs serve, from the application itself; `--version 3.1` converts nullability to JSON Schema 2020-12; `--check` exits 1 when the committed file is stale; `--out -` to standard output |
| `graft export asyncapi [pkg] [--out asyncapi.json] [--profile dev] [--check]` | The AsyncAPI 3.0 document of the application's topics (channels, messages with the Graft envelope headers, a receive operation per consumer group); `--check` for CI |
| `graft docs build [pkg] [--out docs] [--profile dev]` | `graft.api.json`, a self-contained `index.html` and `openapi.json`, as files |
| `graft config secrets [--profile p] [--dir d]` | The secret references (`${awssm://...}`, `${vault://...}`) of a profile's files, read as files: nothing is built or fetched |
| `graft routes [--profile dev] [--json]` | Endpoints with access (public, login, scopes/roles), declared errors, streams |
| `graft health [--url] [--path /readyz] [--timeout]` | Exit 0 on 2xx |
| `graft diagnose [--url] [--token] [--window 30s] [--slow 250ms] [--timeout 10s] [--json] [--fail-on critical\|warning]` | A live analysis of one running instance (see below) |
| `graft version` | CLI version and the project's Graft modules |
| `graft call <METHOD> <path> [--url] [--data json\|@file\|-] [-H "K: v"] [--token t] [--raw]` | One HTTP request to a running app, JSON indented; exit 1 on 4xx/5xx. The token defaults to `$GRAFT_TOKEN`. gRPC: use `grpcurl` (reflection is on in dev) |
| `graft services up [svc...]\|down [svc...]\|status` | Development containers (podman, else docker) named `graft-dev-<svc>` on 127.0.0.1 with the usual ports and password `graft`: postgres, mysql, redis, nats, kafka, jaeger. `up` with no names starts what `go.mod` uses and prints the configuration to point at each. `down` deletes the data |
| `graft bench save\|compare [pkgs] [--name base] [--bench re] [--count 6] [--threshold 10]` | Save a run to `.graft/bench/<name>.txt` (plain `go test -bench` output, so `benchstat` reads it), then compare medians: exit 1 when a benchmark is slower by more than the threshold or allocates more |
| `graft completion bash\|zsh\|fish` | Shell completion |

## Security and supply chain

| Command | What it does |
|---|---|
| `graft security check [pkg] [--profile prod] [--offline] [--fail-on error\|warning\|none]` | The security findings of `doctor` (authentication defaults, JWT, CORS, cookies and CSRF, rate limiting, open management endpoints, timeouts and body limits, endpoints that change state without authentication, secrets written in configuration files), API docs served without a login or with try-it, and govulncheck unless `--offline` |
| `graft secret new [--bytes 32] [--format base64url\|base64\|hex]` | A random secret (`crypto/rand`) for `security.jwt.secret`, session secrets, `actuator.token` |
| `graft password hash` / `graft password verify <hash>` | PBKDF2-SHA256 in `security.DefaultHasher`'s format, password from standard input; bcrypt and argon2id come from `passwordx` in code |
| `graft sbom [binary] [--pkg dir] [--out f]` | CycloneDX 1.5 JSON from the build information in the binary (built first if none is given): every linked module with its version, package URL and go.sum hash |
| `graft licenses [check] [pkgs] [--deny list] [--json]` | The license of each module the build links, from its LICENSE file. `check` fails on the deny list (default AGPL-3.0, GPL-2.0, GPL-3.0, SSPL-1.0) and on unrecognised licenses |

## Operator commands

Run by the application's own binary in tool mode (`GRAFT_TOOL="<name> <args>" ./app`): it is built and wired, nothing is started, and the command uses its configuration, database and broker. Each takes `--profile p` and `--pkg dir`; commands that change data need `--yes`. `graft ops` prints them all.

| Command | What it does |
|---|---|
| `graft tool <name> [args]` | A command your application registers: any component implementing `graft.ToolRunner` (`RunTool(ctx, name, args, out) (handled bool, err error)`), e.g. a backfill |
| `graft jobs stats\|dead\|get\|retry\|delete\|batches\|batch\|cancel-batch\|retry-batch` | Inspect and repair the job queue (`retry --all-dead --yes`) |
| `graft outbox status\|parked\|replay\|delete` | Parked messages (failed `max_attempts` times): `replay` resets their attempts so the relay publishes them again |
| `graft messaging dlq list\|replay <topic>` | Dead letters on `<topic>.dlq`: `list` reads them with a throwaway group; `replay` republishes to the source topic once (a fixed group) with the message id kept for inbox de-duplication. Needs Kafka or NATS |
| `graft cache invalidate <cache> <key>...` / `delete-key <store-key>...` | Remove shared-store entries (`<cache>:<key>`); in-process copies expire by their TTL |
| `graft tenants migrate\|status <id>...` | Database-per-tenant: apply or show migrations per tenant |
| `graft db seed <file.sql>...` / `db schema` / `db shell` | Seed (one transaction per file), the live schema, or `psql`/`mysql`/`sqlite3` connected with the app's settings (the MySQL password in `MYSQL_PWD`, not on the command line) |
| `graft migrate redo [--yes]` | Roll back the newest migration and apply it again (`up/down --to V` for any version) |
| `graft db query <sql> [--limit 100] [--json] [--yes]` | One statement. A read (SELECT, WITH, SHOW, EXPLAIN, ...) runs in a transaction that is rolled back; anything else needs `--yes` and commits |
| `graft db check [--json]` | Every named query against the database: the startup checks, the result columns against the declared row types, declarations without a query and queries without a declaration, lint warnings. Changes nothing; exits non-zero on an error (CI) |
| `graft db gen --out <file.go> [--package p] [--check]` | Go parameter and row types and the `db.One`/`Many`/`Exec`/`CopyFrom` declarations for the named queries, from the database schema; `--check` fails when the file is stale. Run `graft generate` afterwards for the reflection-free codecs |
| `graft console` | An interactive prompt in one wired application: each line is one of these commands without `graft` (`db query SELECT ...`, `jobs stats`, `migrate status`), so the app is built once. `exit` or Ctrl-D leaves |
| `graft logs level [level] [--url] [--token]` | Read or change a running application's log level (`/_graft/loggers`; the token from `GRAFT_ACTUATOR_TOKEN`) |

## `graft diagnose`

Reads a running instance's management endpoints and reports what is wrong,
with the evidence and a suggestion for each finding:

```
graft diagnose --url https://orders-1.internal:9090 --window 30s
```

`/metrics` is read twice, `--window` apart, so the rates, latency percentiles
and trends are those of the window (`--window 0`: one reading, current state
only); `/readyz`, `/_graft/info` and, with the dev tools, `/_graft/queries`
add the state and the slowest SQL. It sends only GET requests, to `--url`;
the token (`--token` or `GRAFT_ACTUATOR_TOKEN`) is sent as a header and never
printed, never over plain `http://` to another machine (use https, or a
loopback address through an SSH tunnel or `kubectl port-forward`), and never
along a redirect, which it does not follow. Text from the target (route
names, SQL, readiness errors) is printed without control characters. Point it at one instance (the management port when `actuator.port`
is set).

| Area | Finds |
|---|---|
| health | failing readiness checks; migrations dirty or pending |
| http | 5xx rate per route (warning at 1%, critical at 5%); 429s; p95 over `--slow` (critical at 5x) |
| saturation | the concurrency limit shedding or full |
| grpc | failure rate and slow methods |
| database | callers waiting for a pool connection (the average wait, `database.max_open_conns`) |
| queries | slow or failing named queries by name; the slowest recent SQL (dev tools) |
| jobs | a growing queue, jobs going dead, high retry rates |
| messaging | consumer lag growing or high, dead-lettered messages, retries |
| outbox | the oldest pending message (warning after 1m, critical after 10m), parked messages, relay failures |
| resilience, upstream | open circuit breakers and HTTP client circuits, bulkhead rejections, failing upstreams |
| cache | the backend skipped, low hit ratios, loader failures |
| runtime | goroutines growing, GC pressure |

Rates need traffic: below 20 events in the window a route is not judged.
Percentiles are estimated from the histogram buckets. `--json` gives the
findings to tools; `--fail-on critical` (or `warning`) exits 1 when one is
found, for a post-deploy or canary gate.

## `graft arch`: architecture rules

Rules over the import graph, in `graft.arch.yaml` at the module root, checked
by `graft arch check` and by `graft check` when the file exists:

```yaml
rules:
  - name: features are isolated
    features: internal/features/{feature}/...
    public: [api]            # other features may import internal/features/x/api only
  - name: layers
    layers:                  # each layer imports only the layers below it
      - handlers: internal/http/...
      - services: internal/service/...
      - store:    internal/store/...
    strict: false            # true: only the layer directly below
  - name: the domain is pure
    from: internal/domain/...
    deny: [database/sql, github.com/Octophyn/graft/db]
    tests: true              # the _test.go files' imports too
  - name: only the store touches the database
    from: ./...
    except: [internal/store/...]
    deny: [github.com/Octophyn/graft/db]
  - name: commands stay thin
    from: cmd/...
    allow: [std, internal/app/..., github.com/Octophyn/graft/...]
    severity: warning        # reported, never fails
```

A rule is exactly one of `features`, `layers`, `deny` or `allow`. Patterns:
`...` is any depth (at the end), `*` one segment, `{name}` captures a feature;
a path relative to the module (`internal/x/...`, or `./x` to be explicit), an
import path (`database/sql`, `github.com/...`), or `std` for the standard
library. The file is checked strictly: an unknown key, a rule with no kind,
a pattern with `...` in the middle is an error with its line, and a pattern
that matches no package is a warning, so a typo cannot switch a rule off.

| Command | Does |
|---|---|
| `graft arch check [--json] [--rules f] [--baseline f]` | Each violation with the file and line of the import, the rule and why; exit 1 on an `error` rule |
| `graft arch check --update-baseline` | Accept today's violations (`.graft/arch-baseline.json`, commit it): from then on only new ones fail, and fixed ones are reported so the baseline can shrink |
| `graft arch graph [--format mermaid\|dot] [--depth 3]` | The module's package graph, packages grouped to `--depth` path segments |
| `graft arch init` | A starter `graft.arch.yaml` from the layout (feature and layer directories, `cmd/`); never overwrites |

The graph is `go list`'s, so build tags, vendoring and module paths are
resolved as the compiler resolves them.
