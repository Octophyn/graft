# Quickstart

Build a small service step by step: a typed endpoint, a stable error, a migration, a test and a production build. It takes about ten minutes.

## 1. Create the project

```bash
graft new shop --template rest
cd shop
```

```
shop/
  main.go                   graft.Run(...): the modules of the application
  internal/hello/hello.go   a feature module with one endpoint
  internal/notes/notes.go   a feature module backed by the database
  migrations/               SQL migrations, embedded in the binary
  config/config.yaml        base configuration
  config/config-dev.yaml    development: SQLite, API docs on
  config/config-prod.yaml   production: Postgres, JSON logs
  app_test.go               tests that boot the whole application in process
  Dockerfile
```

`main.go` lists modules. Nothing is discovered by scanning: what runs is what is listed.

```go
func appOptions() []graft.Option {
	return []graft.Option{
		graft.Name("shop"),
		graft.ConfigDir("config"),
		db.Module(db.WithMigrations(migrations.Files, ".")), // connected and migrated before the server starts
		web.Module(),      // HTTP server, typed routing, API docs
		actuator.Module(), // /healthz, /readyz, /metrics
		security.Module(security.WithAuthenticators(apiKeys())), // deny by default
		hello.Module(),
		notes.Module(),
	}
}

func main() { graft.Run(appOptions()...) }
```

## 2. Run it

```bash
GRAFT_PROFILE=dev go run .
curl localhost:8080/api/v1/hello/ada
```

```json
{"status":"success","msg":"","code":"OK","request_id":"9f2c41d0a7b3e815","trace_id":"","data":{"message":"hello, ada"}}
```

Every response, success or failure, has this shape: the [response envelope](../web/responses.md#the-response-envelope). Open `http://localhost:8080/_graft/docs` for the generated API documentation.

For the development loop, `graft dev` rebuilds and restarts on every change and serves a dev UI at `/_graft/`.

## 3. Read the endpoint

```go
type GreetReq struct {
	Name web.Path[string] // where a value comes from is its type
}

func (r *GreetReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.Name).MinLen(1).MaxLen(40).Doc("Who to greet").Example("ada")}
}

type Greeting struct {
	Message string `json:"message"`
}

type Handlers struct{ g *Greeter }

func NewHandlers(g *Greeter) *Handlers { return &Handlers{g: g} }

func (h *Handlers) Greet(ctx context.Context, in GreetReq) (Greeting, error) {
	return Greeting{Message: h.g.Greet(in.Name.Value)}, nil
}

func Module() graft.Module {
	return graft.NewModule("hello",
		graft.Provide(NewGreeter, NewHandlers), // constructors; dependencies are their parameters
		web.Routes("/api/v1", func(api *web.Router, h *Handlers) {
			web.Get(api, "/hello/{name}", web.Handle(h.Greet,
				web.Name("greet"), web.Summary("Greet someone"), web.Public()))
		}),
	)
}
```

- The request is a struct of typed wrappers; its rules are declared on the real fields, so a rename updates them and a mistake panics at startup.
- A request that breaks a rule never reaches the handler: the client gets `422 VALIDATION_FAILED` listing every violation.
- The handler is a plain function of `(context.Context, Req) (Res, error)`. The same declaration drives binding, validation, the API docs and the contract checks in tests.

More in [Routing](../web/routing.md) and [Requests](../web/requests.md).

## 4. Return an error

Errors carry a stable code that clients can match on:

```go
var ErrNoteNotFound = errs.NotFound("NOTE_NOT_FOUND", "note not found")

func (s *Notes) Get(ctx context.Context, in IDReq) (Note, error) {
	n, err := s.repo.Get(ctx, in.ID.Value)
	if errors.Is(err, db.ErrNotFound) {
		return Note{}, ErrNoteNotFound.With("id", in.ID.Value)
	}
	return n, err
}
```

```json
{"status":"failure","msg":"note not found","code":"NOTE_NOT_FOUND","request_id":"…","trace_id":"","data":{"id":42}}
```

Any other error becomes a generic `500 INTERNAL` that does not leak its message. See [Errors](../concepts/errors.md).

## 5. Add a migration

```bash
graft migrate new add_notes_pinned
```

writes the next numbered pair in `migrations/` (`002_add_notes_pinned.up.sql` and `.down.sql`). In development (`database.migrate: auto`) it is applied at the next start; in production you run `graft migrate up` as a deploy step. See [Migrations](../data/migrations.md).

## 6. Test it

```go
func TestGreet(t *testing.T) {
	app := test.Start(t, appOptions()...)   // the whole app, in process, profile "test"

	app.GET("/api/v1/hello/ada").ExpectStatus(200).ExpectContract()
	app.GET("/api/v1/hello/" + strings.Repeat("x", 41)).ExpectStatus(422).ExpectError("VALIDATION_FAILED")
}
```

```bash
go test ./...
```

`ExpectContract` checks the response against the endpoint's own declaration. See [Testing](../testing/testing.md).

## 7. Generate code

```bash
graft generate
```

writes `graft_gen.go`: typed request binders, response encoders and constructor adapters, so the request path uses no reflection. Without it the application behaves the same, through reflection; run it before you ship and in CI (`graft generate --check`). See [Code generation](../concepts/code-generation.md).

## 8. Ship it

```bash
graft check                        # format, vet, lint, generated code, race tests, vulnerabilities, production checks
graft build --image shop:0.1.0     # release binary and container image
```

Before the first deploy, read the [production checklist](../operations/production.md).

## Next

- [Project structure](project-structure.md): how to lay out a growing service.
- [Modules and dependency injection](../concepts/modules-and-di.md).
- [Database](../data/database.md), [security](../security/overview.md), [background jobs](../async/jobs.md).
