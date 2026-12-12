# Testing

`test.Start` boots a whole application inside a test: the `test` profile, no network port, logs in the test output, automatic stop, and a failure if the application leaves goroutines behind. **v1 API.**

```go
func TestUsers(t *testing.T) {
	app := test.Start(t, web.Module(), UsersModule(),
		graft.OverrideAs[Mailer](NewFakeMailer),                       // swap a component
		test.Config(map[string]any{"cache": map[string]any{"enabled": false}}))

	var u User
	app.GET("/api/v1/users/1").ExpectStatus(200).ExpectContract().JSON(&u)
	app.GET("/api/v1/users/99").ExpectStatus(404).ExpectError("USER_NOT_FOUND")
	app.POST("/api/v1/users").JSON(map[string]any{"name": "Ada", "email": "ada@example.com"}).
		Bearer(token).ExpectStatus(201)
}
```

## Requests

`app.GET/POST/PUT/PATCH/DELETE(path)` or `app.Request(method, path)`, then
chain: `Query`, `Header`, `Cookie`, `Bearer`, `Tenant`, `Body(contentType, s)`,
`JSON(v)`; finish with `Do()` or `ExpectStatus(code)`.

## Assertions on the response

| Method | Checks |
|---|---|
| `ExpectStatus(code)` | status |
| `ExpectError(code)` | a failure envelope with that stable error `code` (`ExpectProblem` is a deprecated alias) |
| `ExpectHeader(k, v)`, `ExpectBodyContains(s)` | |
| `ExpectContract()` | response matches the endpoint's own declaration: the envelope with all six fields, `success`/`failure` matching the status, declared status, data shape, error code in the catalog. A handler that drifts from its declaration fails its test. Also checks SSE events. |
| `JSON(&v)` | decode the envelope's `data` into `v` (success or failure: for a validation error, decode into `[]web.Violation`) |
| `Envelope()` | the whole envelope (`web.Envelope[json.RawMessage]`): status, msg, code, ids |
| `Text()`, `String()`, `Events()` | read the body; `SSEEvent.JSON(&v)` decodes one event's data |
| `app.ReadJSON(conn, &v)` | read a WebSocket message and decode its envelope's data; returns the envelope |

## Helpers

| | |
|---|---|
| `test.Config(map)` | Config values for this app |
| `test.Listen()` | Open a real port (`app.URL()`) instead of in-process |
| `test.Get[T](t, app)` | Resolve a component from the container |
| `test.Eventually(t, timeout, cond, msg)` / `app.Eventually` | Wait for async effects (jobs, consumers) |
| `test.NewClock(start)` | Fake time |
| `test.NewFactory(build)` | Numbered test data; `.With(...)` for variants (see below) |
| `app.Dial(path)` / `app.ReadText(c)` | WebSocket client |
| `app.Descriptor()` | The API descriptor |
| `app.AllowLeaks()` | Opt out of the goroutine-leak check |

## Styles

```go
// 1. Whole app, real modules, swap the edges
app := test.Start(t, appOptions()..., graft.OverrideValueAs[Mailer](&FakeMailer{}))

// 2. One feature, minimal infrastructure
app := test.Start(t, web.Module(), UsersModule())

// 3. With a database: migrated in-memory DB per test
d := dbtest.New(t, migrations)
dbtest.Rollback(t, d, func(ctx context.Context) { /* writes here are undone */ })

// 4. Unit test a service directly: no framework at all
svc := NewOrderService(newFakeStore(), fakeNotifier{})

// 5. Spans
rec := tracetest.Install(t) // then inspect rec after the call
```

## Test data factories

A factory gives every value sensible, distinct defaults, so a test states only
what matters to it. `With` makes a variant (a "trait") that shares the
sequence; `dbtest.Create` inserts through a repository and returns the row with
its generated ID, so related records are just an ID passed along:

```go
var (
    orgF    = test.NewFactory(func(n int) Org { return Org{Name: fmt.Sprintf("org-%d", n)} })
    userF   = test.NewFactory(func(n int) User { return User{Email: fmt.Sprintf("u%d@example.com", n), Role: "member"} })
    adminF  = userF.With(func(u *User) { u.Role = "admin" })
)

dbtest.Rollback(t, d, func(ctx context.Context) {
    acme  := dbtest.Create(t, ctx, orgs, orgF, func(o *Org) { o.Name = "acme" })
    admin := dbtest.Create(t, ctx, users, adminF, func(u *User) { u.OrgID = acme.ID })
    staff := dbtest.CreateN(t, ctx, users, userF, 3, func(i int, u *User) { u.OrgID = acme.ID })
    // ... exercise the code with ctx; everything is rolled back afterwards
})
```

A failed insert fails the test with the type and the database's error.
`dbtest.Create` takes any `dbtest.Builder[T]` (a `Build(mutate ...func(*T)) T`
method); `*test.Factory[T]` is one.

Authenticated tests either mint a token with the app's `security.Issuer` or
override the authenticator with `security.WithSource` (a fake source with a
`security.GrantsFunc` returns whatever roles and permissions the test needs).
With `security.WithCatalog` set, a test app also fails to start on an undefined
role or permission, which catches typos before any request.

## Related

[Modules and dependency injection](../concepts/modules-and-di.md#overrides) for `Override*`; `e2e/harness_test.go` boots
every module in one test.

## Database tests

`db/dbtest`: `dbtest.New(t, migrations...)` gives a migrated in-memory database
per test; `dbtest.Rollback(t, d, func(ctx){...})` undoes everything a test wrote;
`dbtest.Create(t, ctx, repo, factory, ...)` and `CreateN` insert test data built
by a `test.Factory`.
See testing.md.
