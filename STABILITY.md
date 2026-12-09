# Stability and compatibility

This is what you can rely on when you upgrade Graft, and what you cannot.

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

The exact exported API of the v1 modules is recorded in [`api/`](api/README.md) and checked by CI (`make api-check`); a change that removes or alters anything listed there cannot be merged without being a deliberate, reviewed update of those files.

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

- Declarations whose doc comment has a paragraph starting **`Internal:`** (exported only so generated code and sibling modules can use them) or **`Experimental:`** (new, not yet settled), or whose package doc says so. They are excluded from `api/` and may change in any release. The complete list, with the reason for each, is [`cmd/graft/unpromised.txt`](cmd/graft/unpromised.txt) (`make unpromised`, or `graft api unpromised <module>...`). It is generated from the doc comments, CI fails when it is stale, and `graft upgrade` warns about every name in it that your code uses. The main groups are: the helpers `graft generate` emits calls to (`web.Violate`, `web.Parse*`, `web.RegisterCodec`...); the module constructors (`web.NewServer`, `db.New`, `security.New`...); `web.Route`; `web.Router.Handle` (for the security module's protocol endpoints); the login-flow API and magic links (`security.Flow`, `WithFlows`, `WriteEstablished`, `NewMagicLink`: implementing a flow needs `web.Router.Handle`); the CLI protocol (`graft.Describer`, `graft.Report`); and the dev-tools data types. Each is reviewed for graduation into the promise.
- `internal/` packages and unexported identifiers.
- **Generated files.** `graft_gen.go` is tied to the runtime that matches the tool that wrote it. Run `graft generate` after upgrading; a file from a different generation fails the build (it references `web.GeneratedCodeV1` and `di.GeneratedCodeV1`) instead of misbehaving.
- The text output of the `graft` CLI and the dev UI. The JSON they write (`graft.api.json`, `graft doctor`) follows the descriptor rules above.
- Performance characteristics beyond what the benchmarks in the repository assert.

## Upgrading

`graft upgrade [dir...]` reads your application and says what an upgrade breaks: uses of API that was renamed, removed or reshaped, uses of API that is exported but not promised (`Internal:`/`Experimental:`), the pre-1.0 modules you depend on, the Graft versions in `go.mod`, and generated files that are out of date. `--fix` applies the safe rewrites (pure renames and reshaped calls with an unambiguous new form) and regenerates generated files; everything else is reported with what to do instead. Commit before you run it, review the diff, and run it again: it is safe to repeat. It reads source and does not type-check or build, so it finds names it can prove from the text and nothing about changed behaviour; read `CHANGELOG.md` for that. Every change that can break a user gets a rule in `cmd/graft/upgrade.go`, and a test keeps the rules consistent with the frozen API in `api/`.

## How a change is made

1. Additions: add them, run `make api-check` (it reports them as compatible) and `make api-update` to record them.
2. Something shouldn't be public: mark it `Internal:` or `Experimental:` *before* it is in a release, never after.
3. Something is wrong and must change: deprecate it, keep it working, record the replacement; remove it only in a major release.

The behaviour is checked the same way as the API: `e2e/testdata/golden/behaviour.txt` records what clients see for a set of requests (statuses, headers, the envelope and its error codes), and the e2e app's tests fail when it changes.

CI runs gofmt, `go vet`, `go test -race` in every module, the generated-code freshness and equivalence checks, the API compatibility check and the documentation check on every change, plus a fuzzing job over the parsers that face untrusted input and `govulncheck` over every module (`make fuzz`, `make vuln`).

## Releasing

Modules are tagged by directory (`v0.2.0` for the core, `web/v0.2.0`, `messaging/kafka/v0.2.0`...) in dependency order, with the workspace `replace` directives replaced by real versions in each `go.mod`. Each module is versioned on its own: a release covers only the modules that changed (`scripts/release.sh`), and each one is built and tested on its own, as users get it, before it is tagged. Today every module is below `v1.0.0` (all at `v0.2.0`); the promise above starts when the six v1 modules are tagged `v1.0.0`.
