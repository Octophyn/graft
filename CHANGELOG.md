# Changelog

Every change that can affect code or configuration written against an earlier
release: API changes, behaviour changes and fixes. Modules are versioned and
tagged separately (`web/v0.1.0`), so each entry names the modules it touches.

The core, `web`, `db`, `actuator`, `security` and `test` follow the v1
compatibility promise once they reach `v1.0.0` (see
[Stability](DevDocs/reference/stability.md)). The other
modules are pre-1.0 and may change in a minor release; such changes are listed
here, and `graft upgrade` reports the ones it can detect in your code.

## 2026-12-13: v0.3.0 of every module

First public release: the repository is public, so the modules are fetched
through the Go module proxy like any other dependency, with no `GOPRIVATE` or
git credentials.

- **Documentation moved to `DevDocs/`.** Every guide now lives in the
  repository under `DevDocs/` (getting started, concepts, web, data, security,
  async, operations, testing, reference, guides), which is also the source of
  the documentation website. `ARCHITECTURE.md`, `BENCHMARKS.md`,
  `DEVELOPER_EXPERIENCE.md`, `MIGRATING_FROM_SPRING.md` and `STABILITY.md` moved
  there. New: a [configuration reference](DevDocs/reference/configuration.md)
  and an [error code reference](DevDocs/reference/error-codes.md), both
  generated from the source and checked in CI, so they cannot drift from the
  code. `graft upgrade` now points to the Stability page instead of
  `STABILITY.md`.
- **`graft upgrade` annotations in GitHub Actions** (CLI). Under GitHub Actions
  the report is now a list of workflow commands (`::warning file=...,line=...`),
  also available as `--format github`. Before, `actions/setup-go`'s problem
  matcher marked every `file:line:col:` line as an error, so warnings about
  Internal or Experimental API showed as errors in a passing run.
- **`graft new` hint** (CLI). When `go mod tidy` fails in a new project, the
  hint now suggests checking that the Go module proxy is reachable, or
  `--replace`, instead of setting `GOPRIVATE` and git credentials.

## 2026-12-08: v0.2.0 of every module

Every module is at `v0.2.0`, including the first release of `events`,
`messaging/avro`, `messaging/protobuf`, `messaging/rabbitmq`, `messaging/sqs`,
`web/msgpack` and `web/protobuf`. Every module now requires Go 1.27.4.

- **Tenant databases opened during shutdown are closed** (`db`). A
  `TenantDBs.ForTenant` whose open was still in flight when `Stop` ran left
  that tenant's database open (and raced on it): `Stop` now waits for opens in
  flight and closes what they opened; opens after `Stop` fail. Tests can track
  databases left open with `GRAFT_DB_TRACK` (`db.OpenDatabases`, internal);
  the e2e suite fails a test that leaves one open, with the stack that opened
  it. `make ci-slow` runs the tests on two CPUs, as GitHub's runners do.

- **A failed startup releases what it built** (core, `db`). When
  `graft.New` fails (an invalid configuration, a failing invoke) or `Start`
  fails, the components the container constructed that implement
  `io.Closer` are closed, newest first; supplied values are left to their
  owner. Before, the databases built before the error kept their connection
  pools open (two per database), which a process that retries startup
  accumulated. `db.DB` and `db.Datasources` gain `Close` (the same as
  `Stop`, safe to call twice), and a database whose query files fail to load
  is closed before the error is returned. `graft/test`'s leak report now
  shows the goroutines that are new rather than older ones with the same
  stack.

- **Go 1.27.4 is the minimum** for every module (was 1.27.0). Go 1.27.0
  through 1.27.3 carry GO-2026-6859: a client can crash an HTTP/1 server
  through `http.MaxBytesReader`, which `web` uses to bound every request
  body. With the go directive at 1.27.4, the go command fetches a fixed
  toolchain (or, with `GOTOOLCHAIN=local`, refuses an older one) instead of
  building a vulnerable service. `graft doctor` reports an application built
  with an older Go (an error for the prod profile), from the new
  `Report.GoVersion`. CI tests on Go 1.27.4 and the latest stable Go.

- **Hardening of the unreleased named queries, formats and `graft diagnose`**
  (from a security review; behaviour as now documented):
  - `db`: query files are read with the dialect's string rules (backslash
    escapes only on MySQL and in Postgres `E'...'`), and the table checks use
    the same reading, so a literal can no longer hide a tenant table or
    `:tenant`; a `;` inside a query is refused. The startup tenant check needs
    one `tenant_id = :tenant` condition per tenant-scoped table (assignments
    in `SET` do not count) and looks in every schema and at views.
    `readonly` refuses data-modifying CTEs, `SELECT ... INTO` and locking
    reads. An empty list under `NOT IN` now excludes nothing (it matched
    nothing); lists beyond the statement's parameter limit fail with 400
    `TOO_MANY_VALUES`; `:copyfrom` rows and `INSERT` columns may hold
    literals and function calls.
  - `web/protobuf`: the strict unknown-field check costs time and memory in
    proportion to the message (a deep `google.protobuf.Value` could allocate
    gigabytes). `web/msgpack`: conversion is linear in the value's size, nests
    as deep as JSON (10000), and refuses out-of-range timestamps. `web`:
    failures carry `Vary: Accept` once a format is registered.
  - `graft diagnose`: refuses to send the token over plain http to another
    machine, does not follow redirects, strips control characters from what
    the target sends, and rejects metric lines with no name.

- **Request formats and MessagePack/protobuf** (`web`, new modules
  `web/msgpack` and `web/protobuf`; experimental). `Router.RegisterDecoder`
  and `Router.RegisterFormat` read request bodies in other media types by
  `Content-Type` (415 `UNSUPPORTED_MEDIA_TYPE` now lists what is accepted
  when formats are registered); `web.TypedFormat` limits a format to the types
  it handles; failure envelopes use a registered format when `Accept` prefers
  it (JSON otherwise, as before); `BodyDoc.Formats` and `ResponseDoc.Formats`
  put the media types in the descriptor, Graft Docs and OpenAPI.
  `msgpack.Module()`: MessagePack converted from and to the endpoint's JSON,
  so the shape can never differ (no third-party dependency; the decoder is
  bounded and fuzzed). `protobuf.Module()`: generated messages in a
  `graft.web.v1.Envelope` (`envelope.proto`), with `DecodeEnvelope`,
  `Unpack` and `Failure` for Go clients. These modules need the `web` release
  that adds `RegisterFormat`.

- **`graft arch`** (CLI). Architecture rules over the import graph, in
  `graft.arch.yaml`: `features` (features kept apart, with `public`
  packages), `layers` (each imports only the layers below; `strict` for the
  next one only), `deny` and `allow` (with `from`/`except`, import paths,
  module-relative patterns and `std`), `severity` and `tests`. `graft arch
  check` reports each violation with the import's file and line (`--json`;
  exit 1 on an error rule) and warns about patterns that match nothing;
  `--update-baseline` accepts existing violations so only new ones fail.
  `graft arch graph` (Mermaid or DOT) and `graft arch init` (a starter file
  from the layout). `graft check` runs the rules when the file exists.

- **`graft diagnose`** (CLI). A live analysis of a running instance from its
  management endpoints: `/metrics` read twice, `--window` apart (default
  30s), plus `/readyz`, `/_graft/info` and the dev tools' recent queries.
  Reports failing readiness and migrations, HTTP and gRPC error rates and p95
  latency per route (`--slow`), load shedding, database pool waits, slow and
  failing named queries, job queue growth and dead jobs, consumer lag and
  dead-lettering, outbox lag and parked messages, open circuit breakers,
  failing upstreams, cache hit ratios and runtime trends, each with evidence
  and a suggestion. `--json`, and `--fail-on critical|warning` for deploy
  gates. Read-only: GET requests to the given URL only; the token
  (`--token` or `GRAFT_ACTUATOR_TOKEN`) is never printed.

- **Cross-protocol API descriptor** (core, `web`, `rpc`, `messaging`,
  `messaging/protobuf`, `jobs`, `events`; experimental). `graft.api.json` and
  Graft Docs now describe gRPC methods (`rpc`), topics with their consumer
  groups (`topics`), jobs with their schedules (`jobs`) and in-process events
  (`events`) next to the HTTP endpoints, sharing one type catalogue; protobuf
  messages are described from their descriptors. Contributed through the new
  `graft.SurfaceDescriber` interface (`App.Surfaces`); `messaging.NewTopic`
  and `jobs.Define` record their declarations, so a topic only published or a
  job only enqueued is listed too. `graft api check` / `graft diff` report
  breaking changes to gRPC methods, topic messages and codecs (a message
  change without `messaging.WithVersion`) and job payloads (a change that jobs
  already queued cannot be read with), and now also a newly required tenant on
  an endpoint. New `web.BuildAsyncAPI`, an `asyncapi.json` artifact and
  `graft export asyncapi [--check]` (AsyncAPI 3.0).

- **Named SQL queries** (`db`, experimental). SQL in `.sql` files under
  `-- name: X :kind` headers, declared in Go as `db.One[P, R]`, `db.Many`,
  `db.Exec` and `db.CopyFrom` and loaded with `db.WithQueries` (or
  `db.DatasourceQueries`): named parameters, `IN (:ids)` slice expansion,
  `:tenant` from the context (a tenant-scoped table without it is refused),
  `readonly`/`timeout` annotations, batches, multi-row copy within each
  database's parameter limit. Every query is prepared and matched with its
  declaration when the database starts, so a broken query fails startup.
  Per-query spans and the metrics `db_query_duration_seconds` and
  `db_query_errors_total`. `graft generate` emits reflection-free row codecs
  for the declared types (`db.RegisterRowCodec`, internal). New CLI commands:
  `graft db check [--json]` (result columns against the row types, unused and
  missing queries, lints; nothing is executed but reads, in a transaction
  that is rolled back (read-only on Postgres and MySQL)) and `graft db gen --out <file.go>` (parameter and row
  types and declarations from the schema; `--check` for CI). `db.QueryAll`/
  `db.QueryOne` now honour `db:"name"` and `db:"-"` field tags.

- **Message codecs: protobuf and Avro** (`messaging/protobuf`,
  `messaging/avro`, new modules). `protobuf.Codec[*pb.T]()` for generated
  messages; `avro.Codec[T](schema)` for Avro with the schema in code; and
  `avro.RegistryCodec[T](reg, subject, schema)` with a Confluent-compatible
  schema registry: registration on first publish, the standard wire format,
  and schema resolution between writer and reader schemas.
  `avro.RegistryFromSection` reads `url`, credentials (secret references) and
  requires https. Built on `github.com/linkedin/goavro/v2`; every message is
  validated against its writer's schema before decoding (lengths and counts
  within the bytes received, no integer overflow, bounded nesting, 16 MiB at
  most), so a crafted message cannot make a consumer allocate or loop out of
  proportion to its size. `hamba/avro` was not used: it has unfixed
  advisories of that kind (GO-2026-5046, -5047, -5048).

- **`graft mock`** (CLI). Serves an application's API from its description
  (built from the app, or `--descriptor graft.api.json`), with responses built
  from documented examples in the real envelope, declared errors on request
  (`X-Mock-Error: CODE`), and latency and fault injection (`--latency`,
  `--fault-rate`). For front-end teams working before the backend.

- **Security audit events and brute-force lockout** (`security`, experimental).
  Every guard denial is an `AuditEvent` (subject, tenant, IP, endpoint,
  request and trace ids, reason) given to `WithAuditSink` sinks as well as
  logged; `Security.Audit` records the application's own (login, logout,
  role changes). `Security.Lockout()` locks accounts and IPs after repeated
  failed logins (`security.lockout`, on by default: 5 per account, 50 per IP
  in 15 minutes, doubling locks up to 24 hours), answering 429 `LOCKED_OUT`
  with `Retry-After`; the guard applies it to API keys, Basic auth and custom
  authenticators (not to tokens). `WithLockoutStore` shares the state.
- **Behaviour change** (`security`): a client IP that fails API-key or Basic
  authentication 50 times within 15 minutes is now locked out for 15 minutes
  (`security.lockout.enabled: false` restores the old behaviour). Behind a
  proxy, set `security.rate_limit.trust_proxy_header` so clients are told
  apart.

- **Response caching** (`web`, experimental). `Endpoint.Cache:
  web.CacheFor(ttl)` (and the `web.Cache` option) answers repeated GETs from a
  cache after authorization and validation; the key includes the tenant and,
  on authenticated endpoints, the caller (`.Shared()` opts out), plus
  `.VaryBy` headers. Hits are rebuilt into a fresh envelope; errors are not
  cached; concurrent misses run once. In-process store by default,
  `Router.SetResponseCache(store)` for a shared one (any `cache.Store`), and
  `Router.InvalidateCache(ctx, endpoint)` across instances.
- **API tool** (`graft api`): a struct field whose own doc marks it
  `Experimental:` or `Internal:` is left out of the baseline and listed in
  `cmd/graft/unpromised.txt`, like a type or function.

- **Transient and request-scoped components** (core `di`, `web`; experimental).
  `graft.ProvideTransient(ctor)` (or `di.Transient()`) builds a new value at
  every resolution; a `di.Factory[T]` parameter builds one per `New()`.
  `di.WithScope(ctx)` and `di.Scoped(ctx, factory)` give one value per scope,
  closed (`io.Closer`) when it ends; `web.RequestScope()` opens a scope per
  request. `graft generate` recognises `ProvideTransient` and `di.Factory`.
  Outside the v1 promise (`cmd/graft/unpromised.txt`).

- **In-process typed events** (`events`, new module). `events.Publish(ctx,
  bus, ev)` and `events.Subscribe(bus, fn, opts...)`: synchronous subscribers
  in order with their errors returned; `Async()` on a bounded worker pool with
  backpressure, drained on shutdown; `AfterCommit()` delivered only when the
  publisher's transaction commits (`events.Module(events.WithAfterCommit(db.AfterCommit))`).
  Interface-typed subscribers receive every implementing event.

- **Amazon SNS/SQS driver** (`messaging/sqs`, new module). A topic is an SNS
  FIFO topic and each group an SQS FIFO queue subscribed to it; the key is the
  FIFO message group (per-key order, never two of one key at once), and Graft's
  message id de-duplicates. Encrypted by default (KMS for topics, SSE-SQS or
  your key for queues), queue policies admit only the topic, credentials from
  the default AWS chain or an assumed role. Passes the messaging conformance
  suite with `NoRetention`; dead letters are kept and browsable.

- **RabbitMQ driver** (`messaging/rabbitmq`, new module). RabbitMQ 4.0+ over
  AMQP 0.9.1: a topic is a direct exchange, each group gets partitioned quorum
  queues routed by key hash, with a single active consumer per queue (random
  priorities spread partitions over members); persistent messages with
  publisher confirms; delivery counts from the quorum queue; reconnection with
  backoff; TLS and a password that follows secret rotation. It passes the
  messaging conformance suite, except retention for groups that do not exist
  yet (a queue is not a log; new option `messagingtest.NoRetention`). Dead
  letters are kept from the first one, and `messaging dlq list` browses them
  without consuming (new optional `messaging.Browser` interface).

- **Fixed-delay schedules** (`jobs`). `jobs.Add(s, name, jobs.FixedDelay(d),
  job, payload)` enqueues the next run `d` after the previous one finished
  (done or dead), never while it is queued or running; coordinated across
  instances in one transaction. `Every` and cron stay fixed-rate.

- **Fix** (`outbox`): replicas starting together on an empty database no
  longer fail with a duplicate-key error from concurrent `CREATE TABLE` or
  `CREATE INDEX` (seen on Postgres and MySQL), as fixed for `jobs`.

- **`graft graph`** (CLI). Prints the application's dependency graph (every
  component and what it is built from, as wired at startup, without starting
  the app) as text, Graphviz `dot`, `mermaid` or `json`, with lifecycle
  components marked. `--focus Type` keeps one component with its dependencies
  and dependents.

- **Job priorities and a misfire policy** (`jobs`). `jobs.Priority(n)` on
  enqueue and `jobs.DefaultPriority(n)` on `Define` (batch members too):
  workers claim due jobs by priority, then due time; `Info.Priority` shows it.
  A `priority` column (and a `(status, priority, run_at)` index) is added to
  existing `graft_jobs` tables at startup; queued jobs get 0.
  `jobs.CatchUpAll(max)` (with `AllowOverlap`) replays up to `max` missed
  ticks after downtime, oldest first, besides `CatchUp` (the latest one) and
  the default (skip).
- **Fix** (`jobs`): instances starting together on a new or older database no
  longer fail with a duplicate-key error from concurrent `CREATE TABLE`,
  `CREATE INDEX` or column upgrades (seen on Postgres and MySQL).

- **Repository filtering and sorting** (`db`). `Repository.FindBy(ctx,
  db.Query{Where, Sort, Page})` and `CountBy(ctx, conds...)` with conditions
  `Eq`, `Ne`, `Lt`, `Le`, `Gt`, `Ge`, `In`, `Like`, `Contains`, `IsNull`,
  `NotNull`, `And`, `Or` and orders `Asc`/`Desc`, then by ID for stable pages.
  Columns are checked against the repository's mapping (`ErrInvalidQuery`,
  400) and values are always bound, so request input cannot inject SQL.
  `db.ParseSort("-created_at,name", allowed...)` reads a sort parameter,
  accepting only the columns you list. Tenant scoping applies as for `Find`.

- **Test data factories that persist** (`test`, `db/dbtest`). `Factory.With`
  returns a variant ("trait") that applies its mutators to every value and
  shares the parent's sequence. `dbtest.Create(t, ctx, repo, factory, ...)` and
  `CreateN` build, insert through a `db.Repository` and return the values with
  their generated IDs (inside `dbtest.Rollback`, undone afterwards); a failed
  insert fails the test. New API: `Factory.With`, `dbtest.Builder`,
  `dbtest.Create`, `dbtest.CreateN`.

- **Distributed locks and leader election** (`db/lock`, new, experimental).
  `Locker.TryAcquire`, `Acquire` and `Do` take a named lock on the
  application's database (Postgres, MySQL, SQLite), renewed in the background,
  with a fencing token (`Lock.Fence`) and loss notification (`Lost`,
  `Context` with cause `ErrLost`). `lock.Leader("name", (*Svc).Run)` runs a
  function on one instance at a time and fails over within the TTL.
  `lock.Module()` provides the `*Locker`; the `graft_locks` table is created
  at startup (`lock.auto_migrate`, `lock.Schema`).

- **Live credential rotation for Kafka, NATS, Redis and OAuth2 clients**
  (`messaging/kafka`, `messaging/nats`, `cache/redis`, `security/oauth2`). A
  rotated secret behind `sasl_password`, `sasl_oauth_client_secret` or the
  `aws_*` keys (Kafka), `password` or `token` (NATS), or `password` (Redis) is
  used by connections opened from then on, without a restart; open
  connections keep working. A rotation that would change the Kafka SASL
  mechanism or the kind of NATS credentials, or empty a Redis password, is
  refused and logged. `oauth2.ClientConfig.ClientSecretFunc` and
  `Provider.ClientSecretFunc` read the client secret at each token request.

- **Per-endpoint rate limits** (`web`, `security`). `Endpoint.RateLimit:
  web.PerMinute(5)` (also `PerSecond`, `PerHour`, `.WithBurst(n)`,
  `.CountByIP()`, and the `web.RateLimit` option for `Handle`) is a token bucket
  per caller: the authenticated identity, otherwise the client IP (IPv6 per
  /64). Past it the answer is 429 `RATE_LIMITED` with `Retry-After`; refusals
  are audited as `rate_limited`. The security module enforces it with its
  client-IP rules (`security.rate_limit.trust_proxy_header`, `proxy_hops`);
  without the module, `web` enforces it by the connection address. The limit
  appears in the API descriptor (`behaviour.rate_limit`) and `RATE_LIMITED` in
  the endpoint's declared errors. Limits are per instance. New API:
  `RateLimitSpec`, `PerSecond`, `PerMinute`, `PerHour`, `RateLimit`,
  `ErrRateLimited`, `Endpoint.RateLimit`, `Access.RateLimit`, `Route.RateLimit`,
  `BehaviourDoc.RateLimit`.

- **Conditional requests on endpoints** (`web`). `Endpoint.ETag` (a func of
  the response, typically its version) sends an ETag with every successful
  response and answers a matching `If-None-Match` on GET/HEAD with 304;
  `Endpoint.AutoETag` does it with a weak tag over the encoded data (not the
  envelope, whose request id changes). `Endpoint.RequireIfMatch` refuses a
  request without `If-Match` with 428, and `web.IfMatch(ctx, current)` lets the
  handler compare it with the current version and return
  `web.ErrPreconditionFailed` (412) for optimistic concurrency. Comparison as
  RFC 9110: weak for `If-None-Match`, strong for `If-Match`, `*` supported.
  Options for `Handle`: `ETagFrom`, `AutoETag`, `RequireIfMatch`. New API:
  those fields and options, `IfMatch`, `ErrPreconditionFailed`,
  `ErrPreconditionRequired`.

- **`web.Static`:** serves the files of an `fs.FS` (an `embed.FS` compiled
  into the binary, or `os.DirFS`) under a prefix: content type, a strong ETag
  from the content (304 on `If-None-Match`), `Range`, `HEAD`, precompressed
  `.br`/`.gz` siblings when the client accepts them, `StaticSPA` for a
  single-page application's client-side routes, `StaticCache` for
  fingerprinted assets. No directory listings, dotfiles refused, paths cannot
  leave the file system; public unless `StaticAuth`, which fails closed without
  a security module. New API: `Static`, `StaticOption`, `StaticIndex`,
  `StaticSPA`, `StaticCache`, `StaticDotfiles`, `StaticAuth`.

- **`graft export openapi`:** writes the OpenAPI document the application's
  docs offer for download, built from the same endpoint declarations, as
  OpenAPI 3.0.3 (default) or 3.1 (`--version 3.1`: JSON Schema 2020-12
  nullability). `--check` exits 1 when a committed file differs from what the
  code describes, for CI. Both versions pass `openapi-spec-validator`.
- **`graft docs build` (fix):** the command every `graft new` project's README
  lists did not exist. It now writes `graft.api.json`, a self-contained
  `index.html` and `openapi.json` (`--out docs`).

- **`web` (behaviour): a global connection limit.** `server.max_connections`
  (default 10000, 0 for unlimited) caps the TCP connections a server holds
  open at once. Past it, new connections wait in the kernel's accept queue
  until one closes, instead of exhausting file descriptors and memory under a
  flood. Before, connections were unlimited. `graft doctor --profile prod`
  warns when it is 0. New API: `Config.MaxConnections`.
- **`web`: HSTS.** `server.hsts` (`enabled`, `max_age` default one year,
  `include_subdomains`, `preload`) sends `Strict-Transport-Security` on
  responses to HTTPS requests (TLS in the application, or `X-Forwarded-Proto:
  https` from a proxy). Off by default; `graft doctor --profile prod` notes
  when it is off. New API: `Config.HSTS`, `HSTSConfig`.
- **Performance:** an unsampled span with attributes no longer allocates
  (43 ns and 1 allocation before, 11 ns and none now: the attributes stayed on
  the heap whether a tracer was installed or not). The default router's
  request id and tracing steps share one request copy: a traced request makes
  3 allocations fewer.

- **`graft new` (fix):** a new project requires the Graft version of the CLI
  that created it (the one recorded in the binary by `go install
  .../cmd/graft@<version>`), as its `go.mod` comment says; a development build
  uses the latest release. Before, v0.1.0's CLI wrote `v0.0.2`, older than the
  code it generates; Go's module resolution raised it to v0.1.0 whenever the
  project used another released module, which every template does.

## 2026-12-04: v0.1.0 of every module

Every module, including the first release of `secrets/aws`, `secrets/azure`,
`secrets/gcp` and `secrets/vault`, is at `v0.1.0`. Each module now carries
the LICENSE file and requires Go 1.27.0 (the v0.0.x releases required 1.27.4).

- **Secrets from secret managers** (new pre-1.0 modules `secrets/aws`,
  `secrets/gcp`, `secrets/azure`, `secrets/vault`; core). A configuration value
  can reference a secret instead of holding it: `${awssm://prod/db#password}`
  (AWS Secrets Manager), `${gcpsm://shop-jwt}` (GCP Secret Manager),
  `${azkv://shop-vault/db}` (Azure Key Vault), `${vault://secret/data/shop#key}`
  (HashiCorp Vault: KV v1/v2 and dynamic credentials; token, AppRole,
  Kubernetes and JWT logins), and the built-in `${file:///run/secrets/x}`.
  Each provider authenticates with the platform's identity (IAM role, workload
  identity, managed identity, Vault login); credentials are never configuration
  values. A secret is fetched once, retried at startup, and a secret that
  cannot be fetched stops startup: it never falls back to a lower layer's value.
  Values from secrets are always masked. Secrets are fetched again every
  `secrets.refresh_interval` (5m), leases at two thirds of their life, and a
  changed value is applied like a reload, all or nothing, without a restart:
  the database opens new connections with rotated credentials (and closes its
  idle ones), and a rotated JWT secret or actuator token is switched to while
  the previous one stays accepted for `secrets.rotation_grace` (5m); issuers
  from `Security.Issuer` sign with the current secret. New core API, all
  Experimental: `graft.SecretSource`, `config.SecretSource`, `SecretValue`,
  `SecretSourceFunc`, `SecretSettings`, `SecretRotation`, `PermanentSecretError`,
  `Config.SetSecretSource`, `ConfigureSecrets`, `RefreshSecrets`,
  `OnSecretRotation`, `SecretRefs`, `SecretSettingsInUse`. `graft config secrets`
  lists a profile's references without fetching them.
- **Configuration (behaviour):** `${scheme://...}` in a configuration file is
  now a secret reference. Before, `${vault://x}` meant "the environment
  variable `vault`, default `//x`"; `${NAME:default}` is otherwise unchanged.

- **`graft new` (fix):** the project's `go.mod` requires the database drivers
  (pgx, SQLite) and, for the gRPC templates, protobuf at the versions Graft is
  tested with. Before, `go mod tidy` looked up their latest releases over the
  network on every `graft new`: a new project started on untested versions, and
  a failed lookup left it without a tidy `go.mod`. `graft new` also no longer
  warns that it could not build the API docs (it skips that step; the
  templates enable the docs in the dev profile, where they are built at start).
- **`graft generate`:** the warning when build-time API docs cannot be built
  says why (the application did not start with its default profile) and what
  to do (`GRAFT_PROFILE`, or the configuration it needs).

- **`graft generate`: JSON response encoders** (`web`). For every response
  struct of a package's endpoints (and slices, maps and pointers of them) it
  writes an encoder that produces the same bytes as `encoding/json`, used by
  the envelope writer, SSE and WebSocket messages. About a third off a
  request on the framework's benchmarks. What the generator cannot see into
  is encoded by `encoding/json` from inside the generated code; a struct whose
  layout it cannot reproduce stays reflective and is reported. Files with
  encoders reference `web.GeneratedCodeV2`: a file generated by this graft
  needs this `web` (or later); rerun `graft generate` after upgrading. New
  Internal helpers for generated code: `web.RegisterEncoder`, `web.JSONString`,
  `JSONInt`, `JSONUint`, `JSONBool`, `JSONFloat`, `JSONTime`, `JSONBytes`,
  `JSONValue`, `JSONKeys`.
- **`web` (fix):** `\b` and `\f` in the envelope's `msg`, `code` and ids are
  written as `\b` and `\f`, as `encoding/json` writes them, instead of
  `\u0008` and `\u000c` (both are valid JSON).

- **`jobs`, `outbox` (fix):** the jobs worker's polls and cleanups, the
  scheduler's steps, job lease renewals, and the outbox relay's lease checks,
  publishing and cleanup now have deadlines (the visibility timeout, at most
  30 s; a third of it for renewals; the relay's `lease_ttl`). Before, a
  database reply lost to a dead host or a partition stalled the worker or the
  relay for about 15 minutes (until TCP gave up), logging nothing. Found by the
  new chaos tests.
- **`messaging/nats` (behaviour):** a dead connection is now noticed in about a
  minute: the client pings every 20 s and drops the connection after 3
  unanswered pings (new `ping_interval` and `max_pings_out`, and
  `Options.PingInterval` and `Options.MaxPingsOut`). nats.go's defaults
  (2 minutes, 2 pings) took several minutes.
- **Integration tests:** a chaos suite (Toxiproxy, started by
  `scripts/services.sh`) stalls, slows and resets the connections to
  Postgres, MySQL, Redis, NATS and an HTTP dependency while they are in use.

- **CLI, security and supply chain:** `graft security check` (the security
  findings of `doctor` for a profile, default prod, plus API docs served
  without a login, and govulncheck unless `--offline`), `graft secret new`
  (a random key or token), `graft password hash|verify` (PBKDF2, the format of
  `security.DefaultHasher`, read from standard input), `graft sbom` (a
  CycloneDX 1.5 SBOM of the modules linked into a binary) and
  `graft licenses [check]` (the license of every linked module; `check` fails
  on denied or unrecognised ones). CLI only.
- **CLI, development and operation:** `graft console` (an interactive prompt in
  one wired application: each line is an operator command), `graft db query`
  (one statement, rows as a table or JSON; anything but a read needs `--yes`),
  `graft call METHOD path` (one HTTP request to a running app), `graft
  services up|down|status` (postgres, mysql, redis, nats, kafka and jaeger in
  containers for development; with no names, what `go.mod` uses),
  `graft bench save|compare` (benchmark baselines; exits 1 on a regression) and
  `graft completion bash|zsh|fish`.
- **`graft doctor` (behaviour):** a secret in a configuration file is reported
  only when the file holds the value itself, no longer for a `${VAR}`
  reference; such a value in the prod profile is now an **error** (was a
  warning), so `graft check` and `doctor --fail-on error` fail on it.
- **Core:** `graft.Report` (Experimental) gains `ConfigDir`; tool mode accepts
  `GRAFT_TOOL=console` (commands from standard input).
- **Licensing:** every published module now carries the LICENSE file (a
  module's zip holds only its own directory, which is where pkg.go.dev and
  license scanners look).

- **CLI, operator commands:** run by the application's own binary in tool
  mode, so they use its configuration, database and broker, and cost nothing
  unless invoked. `graft tool <name>` runs a command the application registers
  (a `graft.ToolRunner`); `graft jobs` (stats, dead, get, retry, delete,
  batches, cancel or retry a batch), `graft outbox` (status, parked, replay,
  delete), `graft messaging dlq list|replay` (on Kafka and NATS; replay
  republishes to the source topic once), `graft cache invalidate|delete-key`
  (shared stores), `graft tenants migrate|status`, `graft db seed|schema|shell`,
  `graft migrate redo` and `graft logs level` (a running app's log level).
  Commands that change data need `--yes`.
- **CLI, production toolkit:** `graft run` (once, by profile), `graft build`
  (runs `graft check`, then a reproducible static binary; `--image` builds
  the Dockerfile with podman or docker, `--push` pushes it), `graft check`
  (the CI gate: fmt, vet, lint, generated code, race tests, govulncheck,
  `doctor` for a profile, `upgrade`, with a summary), `graft test` (race
  detector on, `--cover`, `--min-coverage`), `graft fmt`, `graft vet`,
  `graft lint` (queries built from values; `context.Background()` where a ctx
  is in scope), `graft vuln`, `graft config validate|show|explain` (the
  configuration a profile binds, with the source of every value),
  `graft routes` (every endpoint with who may call it), `graft health` (probe
  a running app) and `graft version`. They run in the CLI only: applications
  gain no dependency and no cost.
- **Templates:** the development database settings moved to
  `config-dev.yaml`, so a production start without its database DSN fails
  validation (`graft config validate --profile prod`) instead of falling back
  to the development database.
- **`graft new --template rest|grpc|worker|full`** (`graft new --list`):
  `rest` adds notes in a database (SQLite in development, Postgres in
  production, embedded migrations) with writes behind an API key; `grpc` a
  typed gRPC service; `worker` a durable job on a schedule and an
  exactly-once message consumer; `full` all of them. Each comes with tests,
  a `config-dev.yaml` that turns on Graft Docs, and a production config that
  takes secrets from the environment. `make template-check` (in `make ci`)
  builds, vets and tests every template against the checkout.
- **Fix (`actuator`): the probes and `/metrics` answer without credentials
  under deny-by-default security.** `/healthz`, `/readyz`, `/startupz` and
  `/metrics` were not marked public, so with `security.Module()` and its
  default `default_access: authenticated` they answered 401 and load balancer
  or Kubernetes probes failed. To keep `/metrics` private, serve it on the
  management port.
- **Fix (`db`): migrations embedded at the root of a package** (`//go:embed
  *.sql`, `db.WithMigrations(files, ".")`) failed with "file does not exist".
- **OpenTelemetry logs (`otel`):** `telemetry.logs_exporter: otlp` (or
  `stdout`) sends every log record to the collector as well as to the usual
  output, with its attributes (`request_id`, `tenant`...) and the trace and
  span it was logged in; `telemetry.logs_level` (default `info`) sets what is
  exported without changing the output's level. Records are batched; when the
  collector cannot keep up, the bounded queue drops records instead of
  blocking the code that logs.
- **Core:** `App.AddLogHandler(h)` (Experimental) adds a log destination next
  to the configured output, for exporter modules; loggers derived earlier
  reach it too. Without one, logging costs what it did.
- **Go 1.27.0 is the minimum** for every module (was 1.27.4, the newest patch
  release at the time). CI tests on Go 1.27.0 and on the latest stable Go.
  Build with the latest patch release: 1.27.4 fixed GO-2026-6859 in
  `net/http`, which `web` uses. The modules carry the new minimum from their
  next release.
- **Performance:** the request id travels in the context in one allocation
  instead of two (the production middleware set: 7 allocations per request,
  was 8). Both of the plan's timing budgets are met, and `make perf-check`
  (weekly in CI) now guards them as ratios against `net/http` measured in
  the same run: hello is about 45% faster than the hand-written `net/http`
  handler, and ten middleware layers cost no more than on `net/http`.
- **API promise (`db`, `security`):** the connector API (`db.WithConnector`,
  `DatasourceConnector`, `TenantConnector`, `ConnectorFunc`, `ConnectInput`)
  and the one-time store (`security.OneTimeStore`, `MemoryOneTimeStore`,
  `NewMemoryOneTimeStore`, `storetest.OneTimeStore`) are no longer
  Experimental: they join the frozen API in `api/` and the v1 promise from
  `v1.0.0`. Login flows (`security.Flow`, `WithFlows`, magic links) stay
  Experimental until there is a public API for protocol endpoints.
- **Integration suite:** Redis Sentinel failing over under a live store
  (writes resume after about 2 seconds, nothing written before is lost); gRPC
  through Envoy (metadata, deadlines, structured error codes, streaming and
  health survive the HTTP/2 proxy); `make integration-versions` runs the
  database tests on Postgres 15, 16 and 18 and MySQL 8.0, 8.4 and 9.

## 2026-12-03: v0.0.2 of every module

Every published module is released one patch up: `v0.0.2`, and `v0.0.3` for
`messaging/kafka`, `messaging/nats`, `otel`, `rpc`, `security/passwordx` and
`security/webauthn`. All carry the dependency updates below; the changes
listed here are in `messaging/kafka`, `messaging/nats`, `cache/redis`, `db`,
`jobs` and the CLI. `graft new` requires Graft `v0.0.2`.

Connection modes: every driver can now be configured for more kinds of
connection, and code can add anything configuration cannot express.

- **`messaging/kafka`:** `sasl_mechanism` also accepts `OAUTHBEARER` (tokens
  from an OAuth 2.0 token endpoint with the client-credentials grant, renewed
  before they expire: `sasl_oauth_token_url`, `sasl_oauth_client_id`,
  `sasl_oauth_client_secret`, `sasl_oauth_scopes`, `sasl_oauth_extensions`)
  and `AWS_MSK_IAM` (`aws_access_key_id`, `aws_secret_access_key`,
  `aws_session_token`, or the standard AWS environment variables). New
  `OptionsFromSection` (read the section into `Options` without connecting)
  and `DriverWith` (the driver, with a function that adjusts each broker's
  `Options`). New dependency: `golang.org/x/oauth2`.
  *Behaviour:* credentials for one mechanism set together with another
  mechanism (for example `sasl_username` with `OAUTHBEARER`) are now a
  startup error instead of being ignored.
- **`messaging/nats`:** `nkey_seed_file` (a user NKey seed) as a fourth kind of
  credentials; new `OptionsFromSection` and `DriverWith`.
- **`cache/redis`:** new `OptionsFromSection`, `DriverWith`,
  `Options.Customize` (adjust the go-redis options: a credentials provider,
  a dialer, hooks) and `Options.UniversalOptions` (the configured go-redis
  options, to build a client of your own).
- **`db` (Experimental API):** `WithConnector`, `DatasourceConnector` and
  `TenantConnector` open databases through a `driver.Connector` built in code,
  for cloud IAM sign-in, rotating passwords, MySQL with a private CA or a
  custom dialer. Without them nothing changes.
- **`jobs` supports MySQL 8.0.1 or later.** The claim is a transaction
  (`SELECT ... FOR UPDATE SKIP LOCKED`, then `UPDATE`, then reading the rows
  back) at READ COMMITTED; batches, unique keys and the scheduler use MySQL's
  own forms (no `RETURNING`, `ON CONFLICT` or `CREATE INDEX IF NOT EXISTS`),
  and none depends on the driver's `clientFoundRows` setting. On MySQL the
  tables use `DATETIME(6)` and `LONGTEXT`. Postgres and SQLite are unchanged.
- **Fix (`messaging/kafka`): `Publish` returns when its context ends during
  a broker outage.** Once a connected broker died, publishing waited for the
  records' outcome for minutes past the context's deadline, so a request that
  published during an outage hung. It now returns the context's error; the
  records may still be delivered once the brokers are back (at least once).
- **Fix (`db`): `Repository.Update` of an unchanged row on MySQL.** MySQL
  reports rows changed, not rows matched, so saving a row with the values it
  already had returned `ErrNotFound`. `Update` now checks that the row exists
  (tenant-scoped) before reporting not found. Other databases are unaffected.
- **Integration suite, failure and isolation:** Postgres and MySQL killed under
  load with a transaction in flight; Kafka and NATS killed under a live
  publisher and consumer group; a 3-broker Kafka cluster and a 3-node NATS
  JetStream cluster each losing a node; database-per-tenant and tenant-column
  isolation on both databases; poison messages dead-lettered and the inbox
  absorbing duplicate publishes and a full Kafka redelivery; the
  `security/oauth2` login (authorization code with PKCE) against Keycloak.
- **Integration suite:** every `jobs` test (exclusive claims across 4 workers,
  retries, unique keys, crashed workers, the scheduler across 3 instances,
  sequential and parallel batches) now runs on both Postgres and MySQL 8.4.
  Kafka SCRAM-SHA-512 and OAUTHBEARER (Keycloak tokens
  validated by the broker), a SASL mechanism added in code, Postgres with a
  password from a connector, MySQL over verified TLS, Redis Cluster and
  Sentinel. `scripts/services.sh up` starts the extra listeners and nodes.

- **Dependencies:** every module's external dependencies are at their latest
  compatible versions (among them golang-jwt 5.4.0, franz-go 1.22.4, modernc
  sqlite 1.64.0, the MongoDB driver 2.10.1, quic-go 0.66.0, protobuf 1.36.12
  and grpc-gateway 2.34.0). No dependency has a known advisory.

## 2026-12-01: dependency security fixes

`otel/v0.0.2`, `rpc/v0.0.2`, `messaging/kafka/v0.0.2`, `messaging/nats/v0.0.2`,
`security/passwordx/v0.0.2`, `security/webauthn/v0.0.2`. No API or behaviour
change. Upgrade with `go get github.com/Octophyn/graft/<module>@v0.0.2`.

- `golang.org/x/net` v0.63.0 in `otel` and `rpc`: fixes GO-2026-6603,
  GO-2026-6610, GO-2026-6611, GO-2026-6612, GO-2026-6617, GO-2026-6860 and
  GO-2026-6866, of which govulncheck found code paths reaching nine.
- `golang.org/x/crypto` v0.59.0 in `messaging/kafka`, `messaging/nats`,
  `security/passwordx` and `security/webauthn`, and
  `github.com/klauspost/compress` v1.20.5 in `messaging/nats`: advisories on
  the required versions (GO-2026-5013 to 5033, 5932, 6303, 6354, 6355, 6865),
  none reachable from Graft's code.

## v0.0.1 (2026-12-01)

First release: every published module is tagged `v0.0.1` (`v0.0.1`,
`web/v0.0.1`, `db/v0.0.1`...). From here on modules are versioned
independently: `scripts/release.sh` releases any subset of modules, each at
its own version (`scripts/release.sh - web@v0.0.2 db@v0.1.0`), and a module
requires its siblings at their latest released versions.

- **`graft new`** requires Graft `v0.0.1` and runs `go mod tidy` and
  `graft generate` with or without `--replace`.
- **v1 API, reviewed and frozen:**
  - core (`graft`, `config`, `di`, `errs`): modules, dependency injection,
    lifecycle, layered configuration with live reload, errors, logging and
    tracing;
  - `web`, `db`, `actuator`, `security`, `test`.
- **Pre-1.0 modules:** `cache` and `cache/redis`, `jobs`, `messaging` with
  `messaging/kafka` and `messaging/nats`, `outbox`, `otel`, `httpclient`,
  `resilience` with `resilience/shed`, `rpc`, `tenancy`, and the `security`
  extensions `oauth2`, `webauthn`, `authserver` and `passwordx`.
- **CLI (`cmd/graft`):** `new`, `generate`, `dev`, `doctor`, `docs`, `api`,
  `upgrade` and `migrate`.
- **Databases:** Postgres, MySQL 8.0 or later, and SQLite. `jobs` does not
  support MySQL yet and refuses to start on it.
