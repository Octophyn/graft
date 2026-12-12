# Routing

Every route is a typed declaration, so binding, validation, docs and the API descriptor always agree. This page shows the three ways to declare routes, which mix freely in one application.

Graft has no raw-handler API. Every route is a typed declaration, so binding,
validation, docs and the API descriptor always agree. What varies is *how much
ceremony* you write around the declaration. There are three styles, and they mix
freely in one application because they all end in the same `web.Endpoint`.

| Style | Use it when |
|---|---|
| **A. Literal**: `web.Endpoint[Req, Res]{...}` inside `graft.Invoke` | One-off routes, tests, small services, anything that needs a field the options do not cover |
| **B. Options**: `web.Handle(h.Method, web.Summary(...), ...)` | Handlers are methods on a struct; you want the route table to read like a table |
| **C. Group-based**: `web.Routes(prefix, fn, web.GroupName(...), ...)` + style B | A feature module with many routes sharing a prefix, tags, errors or auth |

The same endpoint in all three styles follows. All three register
`GET /api/v1/users/{id}`, documented as `users.get`, tagged `users`, and failing
with `ErrUserNotFound`.

## Style A: literal

```go
func UsersModule() graft.Module {
	return graft.NewModule("users",
		graft.Provide(NewUserStore),
		graft.Invoke(func(r *web.Router, s *UserStore) {
			api := r.Group("/api/v1")
			web.Get(api, "/users/{id}", web.Endpoint[GetUserReq, User]{
				Name: "users.get", Summary: "Fetch a user", Tags: []string{"users"},
				Fails: []*errs.Error{ErrUserNotFound},
				Run: func(ctx context.Context, in GetUserReq) (User, error) {
					return s.Find(in.ID.Value)
				},
			})
		}),
	)
}
```

Every field of `web.Endpoint` is available: `Name`, `Summary`, `Description`,
`Tags`, `Run`, `Status`, `Responses`, `Fails`, `Auth`, `Public`, `Tenant`,
`Deprecated`, `Since`, `Timeout`, `Idempotent`, `StrictJSON`, `Middleware`,
`Hidden`.

Verbose parts: the nesting, the repeated `Tags`/`Name` on each endpoint and the
handler body sitting inside the routing metadata.

## Style B: options and handler methods

Move the logic to methods on a struct, then register the method value. `Req` and
`Res` are inferred from the method.

```go
type UserHandlers struct{ s *UserStore }

func NewUserHandlers(s *UserStore) *UserHandlers { return &UserHandlers{s: s} }

func (h *UserHandlers) Get(ctx context.Context, in GetUserReq) (User, error) {
	return h.s.Find(in.ID.Value)
}

func UsersModule() graft.Module {
	return graft.NewModule("users",
		graft.Provide(NewUserStore, NewUserHandlers),
		graft.Invoke(func(r *web.Router, h *UserHandlers) {
			api := r.Group("/api/v1")
			web.Get(api, "/users/{id}", web.Handle(h.Get,
				web.Name("users.get"), web.Summary("Fetch a user"),
				web.Tags("users"), web.Fails(ErrUserNotFound)))
		}),
	)
}
```

`web.Handle` builds exactly the `Endpoint` literal with the same fields set.
Options (all `web.EndpointOption`): `Name`, `Summary`, `Description`, `Tags`,
`Status`, `Responses`, `Fails`, `Auth`, `Public`, `Tenant`, `Deprecated`,
`Since`, `Timeout`, `Idempotent`, `StrictJSON`, `Hidden`, `Use` (per-endpoint
middleware). `Tags`, `Responses`, `Fails` and `Use` append when repeated.

A plain function works too: `web.Handle(getUser, ...)`. Only a function with the
signature `func(context.Context, Req) (Res, error)` can be registered; there is
no way to register an `http.HandlerFunc`.

## Style C: group-based

`web.Routes` is a module item that replaces `graft.Invoke` + `Group`. Group
options are inherited by every endpoint registered on the group.

```go
func UsersModule() graft.Module {
	return graft.NewModule("users",
		graft.Provide(NewUserStore, NewUserHandlers),
		web.Routes("/api/v1", func(api *web.Router, h *UserHandlers) {
			web.Get(api, "/users/{id}", web.Handle(h.Get,
				web.Name("get"), web.Summary("Fetch a user"), web.Fails(ErrUserNotFound)))
			web.Get(api, "/users", web.Handle(h.List, web.Name("list"), web.Summary("List users")))
			web.Post(api, "/users", web.Handle(h.Create,
				web.Name("create"), web.Summary("Create a user"),
				web.Status(201), web.Timeout(2*time.Second), web.Fails(ErrEmailTaken)))
			web.Delete(api, "/users/{id}", web.Handle(h.Delete,
				web.Name("delete"), web.Summary("Delete a user"),
				web.Auth(web.Scopes("users:write")), web.Idempotent()))
		}, web.GroupName("users"), web.GroupTags("users")),
	)
}
```

`fn` takes the group router first, then any components it needs (injected like
`graft.Invoke`), and may return an `error`. A function of the wrong shape panics
when the module is declared, not at startup.

### Group options

| Option | Effect on each endpoint |
|---|---|
| `web.GroupName("users")` | A `Name` of `get` is published as `users.get`. Endpoints with no `Name` are left alone. |
| `web.GroupTags("users")` | Tags are added in front of the endpoint's own, without duplicates. |
| `web.GroupFails(errs...)` | Added to the endpoint's `Fails`, without duplicates. |
| `web.GroupAuth(web.Roles("x"))` | Used when the endpoint declares no `Auth`. An endpoint marked `Public` stays open; its own `Auth` replaces the requirement, except that it inherits the group's `Via(...)` sources unless it names its own. |
| `web.GroupUse(mw...)` | Middleware for every route in the group (like the arguments of `Router.Group`). |

### Without the module item: `Router.Scope`

`Scope` is `Group` with the same options, for use inside `graft.Invoke` or in
tests. Sub-groups inherit from it; the parent router is not affected.

```go
graft.Invoke(func(r *web.Router, h *UserHandlers) {
	api := r.Scope("/api/v1", web.GroupName("users"), web.GroupTags("users"))
	admin := api.Scope("/admin", web.GroupAuth(web.Roles("admin").Via("jwt")))
	web.Get(admin, "/users", web.Handle(h.List, web.Name("admin_list")))
	// published as "users.admin_list" at /api/v1/admin/users, requiring role "admin" from a login
})
```

## Mixing styles

Nothing forces one style per module. A common shape: style C for the CRUD
routes, a literal for the one odd endpoint.

```go
web.Routes("/api/v1", func(api *web.Router, h *UserHandlers) {
	web.Get(api, "/users/{id}", web.Handle(h.Get, web.Name("get")))
	web.Get(api, "/users/{id}/export", web.Endpoint[GetUserReq, CSVDownload]{
		Name: "export", Run: h.Export, Timeout: 30 * time.Second,
	})
}, web.GroupName("users"), web.GroupTags("users"))
```

## Other endpoint kinds

| Kind | Registered with | Guide |
|---|---|---|
| JSON request/response | `web.Get/Post/Put/Patch/Delete` | [Web](overview.md) |
| Server-Sent Events | `web.SSE(r, path, web.SSEEndpoint{...})` | [Server-Sent Events and WebSocket](streaming.md) |
| WebSocket | `web.WebSocket(r, path, web.WSEndpoint{...})` | [Server-Sent Events and WebSocket](streaming.md) |
| gRPC | `rpc.Unary`, `rpc.ServerStream`, `rpc.ClientStream`, `rpc.Bidi` | [gRPC](../operations/grpc.md) |

SSE and WebSocket endpoints use their own struct (they do not take
`web.Handle`), but they do inherit group defaults (`GroupName`, `GroupTags`,
`GroupAuth`, `GroupFails`).

## Code generation and the routing styles

`graft generate` emits request binders keyed by request *type*, so it does not
care which style registered the route. It does read `graft.Provide`,
`ProvideAs`, `ProvideConfig`, `Supply` and `Invoke` to check wiring and emit
typed constructor adapters. `web.Routes` is not one of those, so the function
you pass to it is wired through the reflective path (which only runs at
startup). Constructors you list in `graft.Provide` still get generated adapters
in every style.

## Choosing

- Starting a feature module: **C**, with handlers as methods.
- Adding a route to an existing style-A module: match the module, then migrate
  it when you next touch it. Mixing is fine.
- Need to set a field no option covers, or the endpoint is a closure over local
  state: **A**.
