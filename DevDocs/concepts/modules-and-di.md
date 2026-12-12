# Modules and dependency injection

An application is a list of modules; each provides components through typed constructors that the container wires by type, once, at startup. This page covers modules, injection, conditions, overrides and the component lifecycle.

The root Go module (`github.com/Octophyn/graft`) contains `graft`, `config`,
`di`, `errs` and `tracetest`, and depends only on a YAML parser.

## Running an application

```go
graft.Run(graft.Name("shop"), graft.Version("1.4.0"), web.Module(), OrdersModule())
```

`Run` builds the container, runs `Invoke` functions, starts components, blocks
until SIGINT/SIGTERM, then shuts down in reverse order. Use `graft.New(opts...)`
to get an `*App` you start and stop yourself (tests do this).

### Options (`graft.Option`)

| Option | Purpose |
|---|---|
| `Name(n)`, `Version(v)` | Application identity (logs, metrics, docs). The name also sets the environment prefix. |
| `Profile(p)` | `prod` (default), `dev`, `test`, `staging`, ... Selects `config-<profile>.yaml` and changes defaults (JSON logs, docs off in prod). Default: `$GRAFT_PROFILE`, else `prod`; `graft dev` sets `dev`. |
| `ConfigDir(dir)` | Where config files live. |
| `Args(args...)` | CLI arguments to parse as flags (default `os.Args[1:]`). |
| `WithConfig(c)`, `WithLogger(l)` | Supply a ready-made `*config.Config` or `*slog.Logger` (tests). |
| `ConfigDefaults(map)` | Values used only where no other source sets the key. |
| `ConfigOverride(map)` | Values that beat every source, flags included. |
| `ShutdownTimeout(d)` | Bounds graceful shutdown (default 30s). |
| `Override*` | Replace a provider; see [Overrides](#overrides). |

Modules are options too, so modules and settings mix freely in one list.

## Modules

A module is a named bundle of items:

```go
func OrdersModule() graft.Module {
	return graft.NewModule("orders",
		graft.ProvideConfig[OrdersConfig]("orders"),
		graft.Provide(NewOrderStore, NewOrderService),
		graft.ProvideAs[Notifier](NewEmailNotifier),
		graft.Supply(clock.System),
		graft.Invoke(registerOrderRoutes),
		graft.OnStart(warmCaches),
		graft.OnStop(flushQueue),
	)
}
```

| Item | Meaning |
|---|---|
| `Provide(ctors...)` | Register constructors: `func(deps...) T` or `func(deps...) (T, error)`. Each result type is a singleton. |
| `ProvideAs[I](ctor)` | Same, and also resolvable as interface `I`. |
| `ProvideConfig[T](section)` | Bind config section to struct `T` and inject it. Binding or validation errors fail startup and list every problem. |
| `Supply(values...)` | Register ready-made values. |
| `Invoke(fns...)` | Run after the whole graph is built, with dependencies injected. Use for registering routes, subscribing handlers. May return an `error`. |
| `OnStart(fn)`, `OnStop(fn)` | Lifecycle hooks around component start/stop. |

Module **order** matters for side-effecting startup: `db.Module()` before
`web.Module()` means the database is connected and migrated before the server
accepts traffic. Dependencies themselves are resolved by type, not by order.

Framework modules declare their own providers; you install them and ask for
their types: `*web.Router`, `*db.DB`, `*jobs.Queue`, `*messaging.Consumers`, ...

## Dependency injection (`di`)

Constructor injection by type, no tags, no scanning.

```go
type OrderService struct {
	store    *OrderStore
	notifier Notifier
}

func NewOrderService(s *OrderStore, n Notifier) *OrderService { return &OrderService{s, n} }
```

- A constructor's parameters are resolved from the container; a missing provider
  fails startup with the type and the requester named.
- Cycles fail startup.
- Everything is a singleton, built on first use in dependency order.
- Depend on an interface by registering with `ProvideAs[I]`.
- `app.Container()` exposes `Invoke`, and `di.Get[T](container)` resolves a type
  (tests, tooling).

### Named, optional, multiple and lazy dependencies

A constructor asks for more than "the one provider of T" by taking a wrapper type from `di` as a parameter. The wrappers are recognised from the signature once at startup (also with generated adapters); nothing runs per request.

| Parameter | Meaning | Registered with |
|---|---|---|
| `di.Named[T]` | every provider of `T` registered with a name; `Get(name)`, `Must(name)` (panics, listing the names), `Names()` | `graft.ProvideNamed("replica", ctor)`, `graft.SupplyNamed(name, v)` |
| `di.All[T]` | every member of the collection of `T`, in registration order; empty is fine | `graft.ProvideMulti[T](ctors...)` (members never conflict) |
| `di.Optional[T]` | `T` if a provider exists; `Get()`, `Present()`, `Or(default)`. A provider that exists but fails still fails startup | any ordinary provider |
| `di.Lazy[T]` | resolved on `Get()`/`Must()`; breaks a would-be cycle. Everything is still built at startup, so `Get` is cheap and concurrency-safe | any ordinary provider |

```go
graft.Provide(NewPrimaryDB),                       // the default *sql.DB
graft.ProvideNamed("replica", NewReplicaDB),       // reachable only by name
graft.ProvideMulti[Plugin](NewAudit, NewMetrics),  // from any module

func NewReports(primary *sql.DB, dbs di.Named[*sql.DB], plugins di.All[Plugin], mail di.Optional[Mailer]) *Reports {
	return &Reports{primary: primary, replica: dbs.Must("replica"), plugins: plugins.Items(), mail: mail.Or(noopMailer{})}
}
```

A named or multi provider is not the default provider of its type. Names must be unique per type. `graft.Override` with the same name replaces a named provider.

### Transient and request-scoped components

Everything above is a singleton, built once at startup. For a component that
must not be shared (a unit of work, a per-request cache, a builder with state),
register it as **transient** and ask for a **factory** (experimental):

```go
graft.ProvideTransient(NewUnitOfWork)   // a new *UnitOfWork wherever it is resolved

func NewOrders(uow di.Factory[*UnitOfWork]) *Orders { return &Orders{uow: uow} }
...
u, err := o.uow.New()                   // a fresh one at every call
```

For **one instance per request**, shared by everything that handles it and
closed when it ends, open a scope per request and use `di.Scoped`:

```go
r.Use(web.RequestScope(log))             // a di scope around every request

func (o *Orders) Place(ctx context.Context, in PlaceReq) (Order, error) {
    u, err := di.Scoped(ctx, o.uow)      // the same *UnitOfWork for this request
    ...
}                                        // closed (io.Closer) when the request ends
```

- A transient is not a singleton: it takes no part in lifecycle hooks, health
  or metrics, and is closed by its scope (or by you), not at shutdown.
- `di.Scoped` builds the value once per scope, even when several goroutines of
  one request ask at once. Outside a scope it returns `di.ErrNoScope`.
- `di.WithScope(ctx)` opens a scope anywhere else: a job, a message handler,
  a batch.
- `di.Factory[T]` of a singleton returns the singleton.
- Nothing is resolved by reflection per request when `graft generate` made the
  adapters; requests that use no scoped component pay one small allocation for
  `RequestScope`.

### Conditions

`graft.When(cond, items...)` includes providers, values, invokes, hooks (and nested `When`s) only if the condition holds while the app is wired. All unconditional items of every module are registered first; the `When` groups are then evaluated in module and declaration order, and one that applies is visible to the ones after it.

| Condition | True when |
|---|---|
| `graft.Property("cache.enabled", "true")` | the config key's value, as text, equals `want` (`""` = set to anything) |
| `graft.Profiles("prod", "staging")` | the profile is one of those |
| `graft.Missing[T]()` / `graft.Present[T]()` | no / some default provider of `T` is registered |
| `graft.Not(c)`, `graft.AllOf(...)`, `graft.AnyOf(...)` | combinations |

```go
// a library offers a default the application replaces by providing its own
graft.When(graft.Missing[Mailer](), graft.ProvideAs[Mailer](NewSMTPMailer))
```

`graft doctor` lists every group and whether it was applied (`Report.Conditions`). Conditions are Experimental (more may be added).

### Overrides

Swap a component without touching modules, mostly in tests:

```go
graft.New(modules..., graft.OverrideAs[Mailer](NewFakeMailer))
graft.New(modules..., graft.OverrideValue(&Clock{}))
graft.New(modules..., graft.OverrideValueAs[Mailer](&FakeMailer{}))
graft.New(modules..., graft.Override(NewFakeStore))
```

A constructor whose result is not provided yet is added.

## Component lifecycle

A constructed value opts into lifecycle by implementing any of these:

```go
type Starter interface{ Start(ctx context.Context) error }  // must return once running
type Stopper interface{ Stop(ctx context.Context) error }   // graceful shutdown
type Runner  interface{ Run(ctx context.Context) error }    // blocking loop; returns on ctx cancel
```

Order: construct → `Invoke` functions → `Start` in dependency order → `OnStart`
hooks → `Run` loops. Shutdown is the reverse: `OnStop` hooks, then each
component in reverse dependency order, stopped completely before the ones it
depends on. That means its `Stop` is called, then its `Run` context is
cancelled and `Run` is waited for. A worker's loop therefore never polls a
database that has already closed. If `ShutdownTimeout` passes while waiting,
the remaining loops are cancelled without waiting, and the error names the loop
that did not return. A non-nil error from `Run` stops the application.

Other interfaces the framework discovers on components, with no registration:

| Interface | Effect |
|---|---|
| `graft.HealthChecker` (`HealthName`, `HealthCheck`) | Included in `/readyz` by the actuator |
| `graft.MetricsSource` | Samples appear on `/metrics` |
| `graft.Describer` (`Artifacts`) | Emits build artifacts for the CLI (`web` uses it for the API descriptor and static docs site). Experimental. |

## Styles of wiring a feature

```go
// 1. Constructor chain (most common)
graft.Provide(NewStore, NewService, NewHandlers)

// 2. Interface-bound adapter (swap in tests or per environment)
graft.ProvideAs[Notifier](NewSMTPNotifier)

// 3. Config-first
graft.ProvideConfig[SMTPConfig]("smtp"), graft.Provide(NewSMTPNotifier)

// 4. Ready-made value (clients built elsewhere)
graft.Supply(prebuiltClient)

// 5. Startup wiring only (no new component): subscribe, register, seed
graft.Invoke(func(c *messaging.Consumers, s *Service) { messaging.Subscribe(c, Topic, "grp", s.On) })
```
