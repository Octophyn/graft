# Stability and compatibility

What you can rely on when you upgrade Graft, and what you cannot.

## What carries the promise

Graft is a set of Go modules versioned independently. The **v1 promise** covers:

| Module | Packages |
|---|---|
| `graft` (core) | `graft`, `config`, `di`, `errs`, `tracetest` |
| `graft/web` | `web` (typed endpoints, validation, middleware, the response envelope, the API descriptor and Graft Docs) |
| `graft/db` | `db`, `db/dbtest` (pool, transactions, migrations, repository, tenancy support) |
| `graft/actuator` | `actuator` (health, metrics, inspection) |
| `graft/security` | `security` (JWT/OIDC, API keys, authorization, CORS, rate limits) |
| `graft/test` | `test` (the in-process test harness) |

Everything else (`cache` and `cache/redis`, `events`, `jobs`, `messaging` with its drivers (`kafka`, `nats`, `rabbitmq`, `sqs`) and codecs (`protobuf`, `avro`), `outbox`, `otel`, `httpclient`, `resilience` and `resilience/shed`, `rpc`, `tenancy`, the secret managers (`secrets/aws`, `secrets/gcp`,
`secrets/azure`, `secrets/vault`), the modules nested under `security`: `security/authserver`, `security/oauth2`, `security/passwordx`, `security/webauthn`, and those nested under `web`: `web/msgpack`, `web/protobuf`) is **pre-1.0**: it is used and tested, but its API may change in a minor release, and each change is noted in the changelog.

The exact exported API of the v1 modules is recorded in [`api/`](../../api/README.md) and checked by CI (`make api-check`); a change that removes or alters anything listed there cannot be merged without being a deliberate, reviewed update of those files.

## What is promised within v1

- **Source compatibility.** Code that compiles against `v1.x` compiles against `v1.y`, `y > x`. New exported declarations arrive in minor releases; nothing exported is removed or changed incompatibly until `v2`.
- **Interfaces do not grow.** Adding a method to an exported interface breaks everyone who implements it, so interfaces you implement (`web.Guard`, `graft.HealthChecker`, `graft.Tracer`...) keep their method sets for all of v1. Interfaces that only Graft implements are sealed with an unexported method.
- **Behaviour.** Documented behaviour does not change; a fix that changes behaviour someone could have depended on is called out in the changelog, and fixes for security problems may change behaviour without notice.
- **Wire formats.** The API descriptor (`graft.api/v1`), the response envelope (`status`, `msg`, `code`, `request_id`, `trace_id`, `data`) and the stable error codes (`USER_NOT_FOUND`, `VALIDATION_FAILED`, `TENANT_MISMATCH`...) change only additively. Error *messages* are for people and may be reworded.
- **Configuration.** Documented keys keep their meaning and defaults; new keys have defaults that preserve old behaviour. A key is renamed or removed only after a deprecation.
- **Operations.** Log attribute names (`request_id`, `trace_id`, `tenant`...), metric names and health endpoint paths follow the same rule.
- **Deprecation.** A deprecated API (`// Deprecated:` in its doc comment) stays for at least two minor releases and is removed no earlier than the next major version.
- **Go versions.** The minimum is the `go` line of the modules' `go.mod`: Go 1.27.4. CI tests every change on that minimum and on the latest stable release. The minimum is raised only in a minor release, and the change is noted in the changelog. Build with the latest patch release of your Go version: patch releases fix vulnerabilities in the standard library.

## What is not promised

- Declarations whose doc comment has a paragraph starting **`Internal:`** (exported only so generated code and sibling modules can use them) or **`Experimental:`** (new, not yet settled), or whose package doc says so. They are excluded from `api/` and may change in any release. The complete list, with the reason for each, is [`cmd/graft/unpromised.txt`](../../cmd/graft/unpromised.txt) (`graft api unpromised <module>...` prints it). It is generated from the doc comments, CI fails when it is stale, and `graft upgrade` warns about every name in it that your code uses. The main groups are: the helpers `graft generate` emits calls to (`web.Violate`, `web.Parse*`, `web.RegisterCodec`...); the module constructors (`web.NewServer`, `db.New`, `security.New`...); `web.Route`; `web.Router.Handle` (for the security module's protocol endpoints); the login-flow API and magic links (`security.Flow`, `WithFlows`, `WriteEstablished`, `NewMagicLink`: implementing a flow needs `web.Router.Handle`); the CLI protocol (`graft.Describer`, `graft.Report`); and the dev-tools data types. Each is reviewed for graduation into the promise.
- `internal/` packages and unexported identifiers.
- **Generated files.** `graft_gen.go` is tied to the runtime that matches the tool that wrote it. Run `graft generate` after upgrading; a file from a different generation fails the build (it references `web.GeneratedCodeV1` and `di.GeneratedCodeV1`) instead of misbehaving.
- The text output of the `graft` CLI and the dev UI. The JSON they write (`graft.api.json`, `graft doctor`) follows the descriptor rules above.
- Performance characteristics beyond what the benchmarks in the repository assert.

## Versions and releases

Modules are versioned and tagged independently, with the module's directory as the tag prefix: `v0.2.0` is the core, `web/v0.2.0` the `web` module, `messaging/kafka/v0.2.0` the Kafka driver. A release covers only the modules that changed, so versions of different modules differ; `go get github.com/Octophyn/graft/<module>@latest` takes the newest of each. Each module is built and tested on its own, as you get it, before it is tagged, and tags are never moved.

Every module is below `v1.0.0` today. The promise above starts when the six v1 modules are tagged `v1.0.0`; until then, read the [changelog](../../CHANGELOG.md) and use [`graft upgrade`](../guides/upgrading.md) when you move.

## How Graft keeps the promise

- The exported API of the v1 modules is recorded in `api/*.txt` and checked on every change: a change that removes or alters anything listed there fails CI unless it is a deliberate, reviewed update.
- What clients see (statuses, headers, the envelope, the error codes) is recorded for a set of requests in a golden file, and the end-to-end tests fail when it changes.
- Every change that can break a user gets a rule in `graft upgrade`, and a test keeps those rules consistent with the recorded API.
