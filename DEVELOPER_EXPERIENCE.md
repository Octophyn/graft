# Developing with Graft

What building a service with Graft is like, from the first command to
production, shown with real output and timings from a fresh project. The
design is in [ARCHITECTURE.md](ARCHITECTURE.md); the performance numbers are in
[BENCHMARKS.md](BENCHMARKS.md).

Timings below were taken on 2026-12-05 on a 4-core laptop **on battery in
power-saving mode**, so a desk machine is faster; they are here to show the
order of magnitude.

## From nothing to a running service

```bash
graft new shop --template full    # rest | grpc | worker | full (graft new --list)
cd shop
graft dev                         # runs, rebuilds and restarts on change; dev UI at /_graft/
```

| Step | Time |
|---|---|
| `graft new shop --template full` (files, `go mod tidy`, `graft generate`) | 0.2 s with dependencies already in the module cache |
| First build (empty build cache: compiles every dependency once) | 53 s |
| Rebuild after editing a line (what `graft dev` does on save) | **0.8 s** |
| `graft generate` on the whole project | 2.2 s |
| Start until ready to serve (SQLite, migrations, gRPC, jobs, messaging, outbox) | **119 ms** |
| Idle memory of that service | 25 MB |

The `full` template is a complete service, ready to extend:
- a public endpoint;
- notes in a database, with embedded migrations, CRUD endpoints and writes
  behind an API key;
- a typed gRPC service;
- a scheduled durable job;
- an exactly-once event consumer.

It comes with tests, development and production configuration, and a
Dockerfile, in 538 lines of Go you write and 303 that `graft generate` writes.
`make template-check` builds and tests every template on every CI run.

## One endpoint is one declaration

```go
web.Post(api, "/notes", web.Endpoint[CreateReq, Note]{
    Name: "notes.create", Summary: "Create a note", Status: 201,
    Auth: web.Scopes("notes:write"),
    Run: func(ctx context.Context, in CreateReq) (Note, error) { return s.Create(ctx, in.Body.Value.Title) },
})

type NewNote struct {
    Title string `json:"title"`
}

func (b *NewNote) Fields() []web.Decl {
    return []web.Decl{web.Field(&b.Title).Required().MinLen(1).MaxLen(200).Example("Buy milk")}
}
```

From that declaration, with nothing else written, the endpoint gets:

- **Binding and validation**, generated as plain Go: path, query, header and
  cookie parameters and the body, every rule checked, and every violation
  reported at once.
- **Access control:** the guard refuses the request before any binding when
  the caller lacks the scope. Endpoints are deny-by-default unless declared
  `Public`.
- **One response shape** for success and failure, with stable error codes.
- **Documentation:** the API docs site at `/_graft/docs`, with a try-it
  console, and an OpenAPI 3 download, from the same declarations and your Go
  doc comments.
- **Observability:** a trace span named after the route, request metrics, the
  request id in every log line.
- **Contract checks in tests:** `ExpectContract()` fails a test when a
  response does not match the declaration.

Here is what a client sees. Every response below is real output of the
generated project:

```json
// POST /api/v1/notes without a key
{"status":"failure","msg":"authentication is required","code":"UNAUTHENTICATED","request_id":"0b03becbcdd646da","trace_id":"","data":null}

// POST /api/v1/notes {"title":""}
{"status":"failure","msg":"request validation failed","code":"VALIDATION_FAILED","request_id":"ab95d85bb1841685","trace_id":"",
 "data":[{"field":"title","in":"body","rule":"required","message":"is required"}]}

// GET /api/v1/notes/0
{"status":"failure","msg":"request validation failed","code":"VALIDATION_FAILED","request_id":"8a215c7250a1a357","trace_id":"",
 "data":[{"field":"id","in":"path","rule":"min","message":"must be at least 1"}]}

// POST /api/v1/notes with a truncated body
{"status":"failure","msg":"request body is truncated JSON","code":"MALFORMED_JSON","request_id":"da2385e0defeb0d2","trace_id":"","data":null}

// POST /api/v1/notes {"title":"Buy milk"}
{"status":"success","msg":"","code":"OK","request_id":"cfb0e450f9147c11","trace_id":"",
 "data":{"id":2928988146353178,"title":"Buy milk","created_at":"2026-12-05T05:57:54.419398368Z"}}
```

`graft routes` lists every endpoint with who may call it and every error it
can return:

```
METHOD  PATH                 NAME               ACCESS             ERRORS
GET     /api/v1/hello/{name} hello.greet        public             INTERNAL,INVALID_PARAMETER,VALIDATION_FAILED
GET     /api/v1/notes        notes.notes.list   public             INTERNAL,INVALID_PARAMETER,VALIDATION_FAILED
POST    /api/v1/notes        notes.notes.create scopes=notes:write FORBIDDEN,INTERNAL,INVALID_BODY,MALFORMED_JSON,PAYLOAD_TOO_LARGE,UNAUTHENTICATED,UNSUPPORTED_MEDIA_TYPE,VALIDATION_FAILED
DELETE  /api/v1/notes/{id}   notes.notes.delete scopes=notes:write FORBIDDEN,INTERNAL,INVALID_PARAMETER,NOTE_NOT_FOUND,UNAUTHENTICATED,VALIDATION_FAILED
GET     /api/v1/notes/{id}   notes.notes.get    public             INTERNAL,INVALID_PARAMETER,NOTE_NOT_FOUND,VALIDATION_FAILED
```

## Less code for the same behaviour

The benchmark suite implements the same four endpoints in every framework
compared, with the same validation and the same response envelope, and a test
checks they all answer alike (`bench/servers.go`):

| Framework | Code for the four endpoints | What you still do by hand |
|---|---|---|
| net/http, chi | about 100 lines: handlers plus parsing, validation and envelope helpers | everything |
| Gin, Echo, Fiber | about 47 lines plus validation tags | error codes, envelope, docs, OpenAPI, contract checks |
| **Graft** | **20 lines of declarations** plus the rules | nothing from the column on the left |

## Development loop

| Need | Command |
|---|---|
| Run with live reload and a dev UI (requests, SQL with timings, outbound calls, routes, beans, config provenance) | `graft dev` |
| Regenerate binders, encoders and docs after changing a type | `graft generate` (or let `graft dev` do it) |
| Run tests (race detector on) | `graft test` |
| Start the databases and brokers `go.mod` uses, in containers | `graft services up` |
| Send a request to the running app | `graft call POST /api/v1/notes --data '{"title":"x"}'` |
| See every setting, its value and where it came from | `graft config show` / `graft config explain server.port` |
| See how the components are wired | `graft graph --format mermaid` |
| Give a front end the API before the backend exists | `graft mock` (example responses; `X-Mock-Error: CODE` for a declared error) |

Tests start the whole application in process, with no port, and fail when it
leaves goroutines behind; `db/dbtest` gives each test a throwaway database:

```go
app := test.Start(t, appOptions()...)
app.POST("/api/v1/notes").Header("X-API-Key", key).JSON(NewNote{Title: "x"}).
    ExpectStatus(201).ExpectContract()
```

## Mistakes caught early

| Mistake | Caught by |
|---|---|
| A constructor's dependency nobody provides, or a cycle | `graft generate` (`file:line`) and startup, with the chain of types |
| A configuration value of the wrong type or out of range | startup, naming the key and the source that set it |
| A secret that cannot be fetched | startup, naming the key and the reference (never the value) |
| An endpoint declaring `Auth` with no security module installed | startup |
| A SQL query built by string concatenation; `context.Background()` where a request context exists | `graft lint` |
| A migration file edited after it was applied; a dirty migration | `graft migrate check`, startup in `migrate: check` mode |
| A breaking change to the HTTP API | `graft docs diff` in CI |
| A breaking change to your Go API (for libraries) | `graft api check` |
| Production settings left at development values (CORS `*` with credentials, no timeouts, open management endpoints, secrets written in config files, unlimited connections) | `graft doctor --profile prod`, `graft security check` |
| Generated code from another Graft version | the build fails, naming the version constant |

## Shipping

```bash
graft check                # fmt, vet, lint, generated code fresh, race tests, govulncheck, doctor, upgrade
graft build --image        # static, stripped release binary (24.6 MB for the full template), then the image
graft sbom --out sbom.json # CycloneDX SBOM of what the binary links
graft export openapi       # the OpenAPI document (3.0 or 3.1) for gateways and generators; --check in CI
graft export asyncapi      # the AsyncAPI 3.0 document of your topics
graft licenses check       # every linked module's license against a deny list
```

Production configuration comes from the environment or a secret manager
(`${awssm://prod/shop/db#dsn}`, Vault, GCP, Azure), and a rotated secret reaches
the running service without a restart.

## Operating

Operator commands run inside the application's own binary, with its
configuration and connections, so there is no second copy of anything to keep
in step:

```bash
graft migrate status | up | redo
graft jobs stats | dead | retry --all-dead --yes
graft outbox parked | replay --all --yes
graft messaging dlq list orders | replay orders --yes
graft cache invalidate products 42 --yes
graft console              # an interactive prompt: db query SELECT ..., jobs stats, migrate status
graft logs level debug     # change a running instance's log level
graft health               # probe /readyz
graft diagnose --url https://shop.internal --fail-on critical
                           # errors, latency, saturation, slow queries, backlogs, open circuits,
                           # each with a suggestion; a deploy gate with --fail-on
```

## Upgrading Graft

`graft upgrade` reads your code and reports what a new Graft version changes
for it: renamed or reshaped API, use of API outside the stability promise,
stale generated files. `--fix` applies the safe rewrites. The six v1 modules
keep their API, checked against recorded baselines on every CI run.
