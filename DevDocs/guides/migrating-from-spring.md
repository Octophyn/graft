# Migrating from Spring Boot

Spring Boot concepts mapped to Graft, one resource written both ways, and what does not carry over. The last section covers coming from Gin, Echo or chi.

For a team that knows Spring Boot and is moving a service (or starting its next one) on Graft. It maps what you know to what exists, shows the Graft side with code that compiles and is tested in this repository, and says plainly what has no equivalent.

**How to read the code in this guide.** Every Go excerpt is taken from `e2e/`, which CI builds and tests (file names are given); excerpts are abridged where a `...` or a comment says so. The Java excerpts are typical Spring code written for contrast; they are illustrations, not tested, and your project will differ.

**Maturity.** `graft` (core), `web`, `db`, `actuator`, `security` and `test` carry the v1 promise (see [Stability](../reference/stability.md)). `cache`, `events`, `jobs`, `messaging` (and its drivers and codecs), `outbox`, `otel`, `httpclient`, `resilience`, `rpc`, `tenancy`, the secret managers (`secrets/*`), `web/msgpack`, `web/protobuf` and the `security/*` sub-modules (`oauth2`, `authserver`, `passwordx`, `webauthn`) are used and tested but pre-1.0: their API may change in a minor release. Every module is released (all at `v0.2.0` today) and versioned on its own (see [Modules](../reference/modules.md)); below `v1.0.0` nothing is promised yet. The security review so far was done by the framework's author, not an independent party.

## 1. The shift in mental model

| Spring Boot | Graft |
|---|---|
| Behaviour comes from annotations, component scanning and runtime proxies | Behaviour is written down: an explicit module list, explicit constructors, explicit transactions. There are no annotations and no proxies. |
| `@GetMapping` methods on a controller class | A handler method on a plain struct, registered with `web.Get(api, path, web.Handle(h.Get, ...))` (or a `web.Endpoint[Req, Res]{...}` literal): a typed value, not an annotation. There is no supported raw-handler API: every application endpoint is typed, documented and guarded. |
| Request binding by parameter annotations (`@PathVariable`, `@RequestParam`, `@RequestBody`) | A request is a struct of typed wrappers (`web.Path[int]`, `web.Query[string]`, `web.Header[T]`, `web.Cookie[T]`, `web.Body[T]`). |
| Bean Validation annotations on fields | A `Fields()` method on the type with typed rules that reference the real fields, so a rename updates them and a mistake panics at startup. |
| `@Transactional` on a method | `db.Tx(ctx, d, func(ctx) ...)` around the code, with the transaction carried in the `context.Context`. |
| Auto-configuration from the classpath | You list the modules you want, in order: `graft.Run(otel.Module(), db.Module(...), web.Module(), actuator.Module(), ...)`. |
| One long-lived JVM with a JIT | A static binary with no JIT warm-up; a minimal service idles at about 11 MB RSS (measured with `bench/`). End-to-end startup time was not benchmarked. |

If one thing is going to surprise a Spring developer it is the first row: there is no framework magic to look things up in. When something happens it is because a line of your code, or a module you listed, did it.

## 2. Concept map

| Spring | Graft | See |
|---|---|---|
| `spring-boot-starter-web`, `@RestController` | `web.Module()`, `web.Get/Post/Put/Patch/Delete` with `web.Endpoint[Req, Res]` | `e2e/users.go` |
| `@PathVariable`, `@RequestParam`, `@RequestHeader`, `@CookieValue`, `@RequestBody` | `web.Path`, `web.Query`, `web.Header`, `web.Cookie`, `web.Body` | `e2e/params.go` |
| `@Valid`, `@NotBlank`, `@Size`, `@Min`, `@Email`, custom constraints | `Fields()` rules (`Required`, `MinLen`, `MaxLen`, `Min`, `Max`, `Range`, `Email`, `Default`, ...); a `Validate() error` method for cross-field rules | `e2e/users.go`, `e2e/orders.go` |
| `@ControllerAdvice`, `ResponseStatusException`, `ProblemDetail` | `errs.NotFound("CODE", "message")` and friends; every error is a failure envelope (`{"status":"failure","msg","code","request_id","trace_id","data"}`) with a stable `code` and the `request_id`. Declare what an endpoint can return in `Fails:` | `e2e/users.go` |
| `@Component`, `@Service`, constructor injection | `graft.Provide(NewThing)`: the constructor's parameters are its dependencies, resolved by type | `e2e/greeter.go` |
| `@Bean`, interface injection | `graft.ProvideAs[Interface](constructor)` | `e2e/greeter.go` |
| `@Scope("prototype")`, `ObjectProvider<T>`, `@RequestScope` | `graft.ProvideTransient(ctor)` with a `di.Factory[T]` parameter (`New()` builds a fresh one); `web.RequestScope()` plus `di.Scoped(ctx, factory)` for one per request, closed at its end (experimental) | `di/scope.go` |
| `@ConfigurationProperties`, `application.yml` | `graft.ProvideConfig[T]("section")`, a struct with `default:"..."` and `validate:"..."` tags | `e2e/greeter.go`, `e2e/config/` |
| `@Profile`, `application-{profile}.yml` | `GRAFT_PROFILE=prod`, `config-prod.yaml` over `config.yaml` | `e2e/config/` |
| `@PostConstruct`, `@PreDestroy`, `SmartLifecycle` | `graft.OnStart`, `graft.OnStop`, and `Start/Stop/Run` methods on a provided type | `e2e/greeter.go` |
| `@Transactional`, `propagation = NESTED` | `db.Tx`, `db.Tx(..., db.Nested())` (a savepoint) | `e2e/notes.go` |
| `TransactionSynchronization.afterCommit` | `db.AfterCommit(ctx, fn)`: runs only if the transaction commits | `e2e/notes.go` |
| Spring Data JPA repository | `db.NewRepository[T, ID](d, "table")`: `FindByID`, `Find(Page)`, `FindBy(Query)` (filters, sort), `Insert`, `Save`, `Update`, `Delete`, `Count`, `Exists`, plus your own SQL | `e2e/notes.go` |
| Spring Data `@Query("...")`, `NamedParameterJdbcTemplate`, sqlc | Named queries: SQL in `.sql` files (`-- name: ListOrders :many`, `:param` names, `IN (:ids)` lists), declared as `db.Many[P, R]("ListOrders")` and loaded with `db.WithQueries(fsys, "queries")`. Checked at startup against the database; `graft db check` in CI; `graft db gen` writes the parameter and row types from the schema | `e2e/queries.go` |
| Flyway / Liquibase (`spring.flyway.enabled`, `flyway validate`, `flyway migrate`, `flyway repair`) | Embedded SQL files `001_name.up.sql` / `.down.sql` with checksums, applied at startup (`database.migrate: on\|off\|check\|auto`). `graft migrate up\|down\|status\|check` is `migrate`/`info`/`validate`; `migrate: check` refuses to start against a database that is behind or edited; `graft migrate resolve` is `repair`; schema drift detection (`graft migrate check`, `accept-schema`) compares the live schema with what the migrations produced | `e2e/migrations/` |
| `spring.cache.type`, `@ConditionalOnProperty` on a cache, `DataSource` beans (primary + secondary), `@Qualifier` | `cache.driver` / `database.driver` / `messaging.driver` plus named instances: `cache.Typed(mgr, "users")`, `ds.Get("reporting")`, `brokers.Get("audit")` | `e2e/backends.go` |
| `spring.datasource.*` / HikariCP settings, `spring.kafka.properties` (`sasl.mechanism`, `security.protocol`), a custom `DataSource` for AWS RDS IAM or a secrets manager | `database.*` and `messaging.kafka.*` keys (TLS; SASL PLAIN, SCRAM, OAUTHBEARER, AWS_MSK_IAM); in code, `db.WithConnector` for a `driver.Connector` of your own and `kafka.DriverWith` for any client option | `integration/connections_test.go` |
| `@Cacheable` on a controller method (whole responses) | `Endpoint.Cache: web.CacheFor(ttl)`: per caller and tenant by default, `.Shared()`, `.VaryBy(...)`; `router.InvalidateCache(ctx, name)` (experimental) | `web/respcache.go` |
| `@Cacheable`, `@CacheEvict` | `cache.Typed[K, V](mgr, "name")` (or `cache.NewMemory`) with `GetOrLoad` (concurrent lookups of one key share one load; errors are not cached) and an explicit `Delete` | `e2e/notes.go` |
| `@Scheduled(cron = ...)`, `fixedRate`, `fixedDelay` | `jobs.Cron("@hourly", nil)`, `jobs.Every(d)` (fixed rate) or `jobs.FixedDelay(d)` registered on `jobs.Scheduler`; a tick fires once cluster-wide | `e2e/jobs.go` |
| `@Async`, a task executor with a queue | `jobs.Define[Payload]("name")` and `Enqueue`: durable, retried with backoff, stored in your database. For fire-and-forget in-process work, a goroutine you manage. | `e2e/jobs.go` |
| Spring Cloud AWS `@SqsListener`, `SqsTemplate`, `SnsTemplate` | `messaging.Topic[T]` on the `sqs` driver: SNS FIFO topics fanning out to one SQS FIFO queue per group, per-key order, encryption by default | `messaging/sqs` |
| `@RabbitListener`, `RabbitTemplate` (Spring AMQP) | `messaging.Topic[T]` on the `rabbitmq` driver: quorum queues, publisher confirms, per-key order, the same retries and dead-letter topic as the other drivers | `messaging/rabbitmq` |
| `KafkaAvroSerializer` / `KafkaAvroDeserializer`, `KafkaProtobufSerializer`, `schema.registry.url` | `messaging.WithCodec(avro.MustRegistryCodec[T](reg, subject, schema))` (Confluent wire format, schema resolution) or `protobuf.Codec[*pb.T]()`; `messaging.schema_registry` in configuration | `messaging/avro`, `messaging/protobuf` |
| `@KafkaListener`, `KafkaTemplate`, Spring Cloud Stream | `messaging.Topic[T]` with consumers, retries and a dead-letter topic; Kafka, NATS, RabbitMQ and SNS/SQS drivers; an in-memory broker for tests and development | `e2e/messaging.go` |
| Spring Data `findAll(Specification, Pageable)`, `Sort.by(...)`, derived queries (`findByStatusOrderByCreatedAtDesc`) | `repo.FindBy(ctx, db.Query{Where: []db.Cond{db.Eq("status", s)}, Sort: []db.Order{db.Desc("created_at")}, Page: db.Page{Limit: 20}})`, `repo.CountBy`; `db.ParseSort(param, allowed...)` for `?sort=`. No query-method naming: conditions are values | `db/query.go` |
| `ApplicationEventPublisher`, `@EventListener`, `@TransactionalEventListener`, `@Async` listeners | `events.Publish(ctx, bus, OrderPlaced{...})` and `events.Subscribe(bus, fn, events.AfterCommit(), events.Async())`; interface subscribers receive every implementing event | `events` |
| ShedLock (`@SchedulerLock`), Spring Integration `LockRegistry` / `LeaderInitiator` | `locker.Do(ctx, "name", ttl, fn)` for exclusive work, `lock.Leader("name", (*Svc).Run)` for a singleton loop; on the application database, with a fencing token | `db/lock` |
| The transactional outbox you wrote by hand | `outbox.Publish(ctx, ...)` inside the transaction; a leader-elected relay publishes after commit; an inbox gives exactly-once effects | `e2e/notes.go` |
| Spring Security resource server (JWT/OIDC), API keys, CORS | `security.Module(...)`; per endpoint `Auth: web.Authenticated()` or `web.Scopes("users:write")` | `e2e/security.go` |
| `RestTemplate`, `WebClient`, OpenFeign | `httpclient`: retries for idempotent calls, per-endpoint circuit breaker, timeouts, trace and request-id forwarding, typed JSON helpers | `e2e/upstream.go` |
| Resilience4j | `resilience`: timeout, retry, circuit breaker, bulkhead, rate limiter, hedging, fallback, load shedding | `e2e/resilience.go` |
| ArchUnit, Spring Modulith's module boundaries (`ApplicationModules.verify()`) | `graft.arch.yaml` with `graft arch check` (also in `graft check`): isolated features with a public package, layers, denied and allowed imports, a baseline for existing code | `cmd/graft/arch_test.go` |
| `HttpMessageConverter`s (`produces`/`consumes`, `ProtobufHttpMessageConverter`, a MessagePack converter) | `router.RegisterFormat(...)`, or `msgpack.Module()` / `protobuf.Module()`: chosen by `Accept` and `Content-Type`, the same envelope and validation as JSON, 406/415 otherwise, listed in the docs and OpenAPI | `web/msgpack`, `web/protobuf` |
| Spring Boot Admin, reading Actuator metrics by hand | `graft diagnose --url ...`: error rates, latency, pool waits, slow named queries, backlogs, open circuits, each with a suggestion; `--fail-on critical` as a deploy gate | `e2e/diagnose_test.go` |
| Actuator | `actuator.Module()`: `/healthz`, `/readyz`, `/startupz`, Prometheus `/metrics`, `/_graft/info,beans,config,routes,loggers,pprof` | `e2e/app.go` |
| Micrometer + OpenTelemetry agent | `otel.Module()`: spans for every request, SQL statement, transaction, job and message; `traceparent` propagated through database rows and message headers | `e2e/app.go` |
| Bucket4j / Resilience4j `@RateLimiter` on a controller method | `Endpoint.RateLimit: web.PerMinute(5)` (per signed-in user, else per client IP; 429 `RATE_LIMITED` with `Retry-After`); `.CountByIP()` for login-style endpoints | `web/ratelimit.go` |
| Spring Security `AuthenticationEventPublisher`, `AbstractAuthenticationFailureEvent` listeners, account lockout (`LockedException`) | `security.WithAuditSink(sink)` receives every denial as an `AuditEvent`; `sec.Audit(...)` records your own; `sec.Lockout()` (`Check`/`Failed`/`Succeeded`) locks accounts and IPs, and the guard applies it to API keys and Basic auth (experimental) | `security/audit.go`, `security/lockout.go` |
| `ShallowEtagHeaderFilter`, `ResponseEntity.eTag(...)`, JPA `@Version` with `If-Match` | `Endpoint.AutoETag` or `Endpoint.ETag: func(n Note) string { return n.Version }` (304 on `If-None-Match`); `RequireIfMatch` plus `web.IfMatch(ctx, current)` and `web.ErrPreconditionFailed` (428/412) for optimistic concurrency | `web/conditional.go` |
| `spring.web.resources.static-locations`, `ResourceHandlerRegistry` | `web.Static(r, "/app", fsys, web.StaticSPA("index.html"))`: an `embed.FS` in the binary or a directory, with ETags, precompressed files and SPA routing | `web/static.go` |
| Springwolf (AsyncAPI for `@KafkaListener` / Spring Cloud Stream) | Topics, consumer groups, gRPC methods, jobs and events in the same descriptor and Graft Docs as HTTP; `graft export asyncapi` writes AsyncAPI 3.0; `graft api check` flags breaking message and job-payload changes | `e2e/surface_test.go` |
| springdoc / Swagger UI | Graft Docs at `/_graft/docs` (with a try-it console) generated from the same declarations, and `graft.api.json` | `e2e/config/config.yaml` (`server.docs`) |
| Spring Boot DevTools | `graft dev`: rebuild and restart on change, with a dev UI | `cmd/graft` |
| start.spring.io | `graft new <name> --template rest\|grpc\|worker\|full` | `cmd/graft` |
| `spring-boot:run`, `spring-boot:build-image`, the CycloneDX plugin, the OWASP dependency check | `graft run`, `graft build --image` (after `graft check`: fmt, vet, lint, tests, govulncheck, doctor), `graft sbom`, `graft licenses check`, `graft vuln` | `cmd/graft` (`graft help`) |
| Spring Cloud Vault, Spring Cloud AWS / GCP / Azure secrets (`spring.config.import=vault://`, `aws-secretsmanager:`) | `${vault://...}`, `${awssm://...}`, `${gcpsm://...}`, `${azkv://...}` in the configuration with `vault.Module()`, `aws.Module()`, `gcp.Module()`, `azure.Module()`; refreshed and rotated without a restart | `config/secrets.go`, `secrets/*` |
| `@SpringBootTest`, `MockMvc`, `TestRestTemplate` | `test.Start(t, options...)`: the whole application in-process, no port, a throwaway database, goroutine-leak checking | `e2e/harness_test.go` |
| gRPC starters | `rpc.Module()`, guarded by the same security module as HTTP | `e2e/grpc.go` |
| Multi-tenancy (hand-rolled) | `tenancy.Module()`: resolve, enforce and isolate a tenant across HTTP, gRPC, database, cache and config | `e2e/tenants.go` |

## 3. One resource, side by side

### The controller, the request and its validation

Typical Spring:

```java
@RestController
@RequestMapping("/api/v1/users")
class UserController {
    private final UserService users;
    UserController(UserService users) { this.users = users; }

    @PostMapping
    @ResponseStatus(HttpStatus.CREATED)
    User create(@Valid @RequestBody CreateUser body) { return users.create(body); }

    @GetMapping("/{id}")
    User get(@PathVariable @Min(1) int id) { return users.get(id); }
}

record CreateUser(@NotBlank @Size(min = 2, max = 50) String name, @Email @NotBlank String email) {}
```

Graft (`e2e/users.go`): the request type holds typed wrappers, and the rules live in `Fields()` next to the data they constrain.

```go
type GetUserReq struct{ ID web.Path[int] }

func (r *GetUserReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.ID).Min(1).Doc("Numeric user id").Example(1)}
}

type CreateUserBody struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (b *CreateUserBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Name).Required().MinLen(2).MaxLen(50).Doc("Display name").Example("Ada Lovelace"),
		web.Field(&b.Email).Required().Email().Doc("Must be unique").Example("ada@example.com"),
	}
}

type CreateUserReq struct{ Body web.Body[CreateUserBody] }

web.Post(api, "/users", web.Endpoint[CreateUserReq, User]{ // literal form; web.Handle(h.Create, ...) is the shorter equivalent
	Name: "users.create", Summary: "Create a user", Tags: []string{"users"},
	Status: 201, Timeout: 2 * time.Second,
	Fails: []*errs.Error{ErrEmailTaken},
	Run: func(_ context.Context, in CreateUserReq) (User, error) {
		// in.Body.Value is a validated CreateUserBody
		...
	},
})
```

Things that differ from Spring and matter in practice:

- **A request that breaks a rule never reaches `Run`.** The client gets a 422 `VALIDATION_FAILED` problem listing every violation with the field that caused it (`items[1].qty`), not just the first. A malformed value is a 400. (Spring's default for a failed `@Valid` is a 400; Graft separates "cannot be read" from "was read and is not acceptable".)
- **Rules are typed, so mistakes fail at startup.** `Min` on a string, or a path field that is not in the path, panics when the route is registered; a misspelled annotation attribute in Spring fails at runtime or silently.
- **`Validate() error`** on the request type is the place for cross-field business rules, run after the typed rules pass (`e2e/orders.go`).
- **The same declarations produce the docs.** Summary, examples, `Fails`, auth and the rules appear in Graft Docs and in `graft.api.json`. There is no separate annotation layer to keep in step.
- **No routing by method name or class.** Routes are values. `web.Routes("/api/v1", func(api *web.Router, h *UserHandlers) {...}, web.GroupTags("users"))` is the equivalent of a `@RestController` with a class-level `@RequestMapping`: the prefix, tags, `Fails` and auth set on the group are inherited by every endpoint in it, and the handler methods live on an ordinary struct (`e2e/users.go`).

### Errors

```java
@ResponseStatus(HttpStatus.NOT_FOUND) class UserNotFound extends RuntimeException { ... }
```

```go
var ErrUserNotFound = errs.NotFound("USER_NOT_FOUND", "user not found")

return User{}, ErrUserNotFound.With("id", in.ID.Value)
```

An error is a value with a **stable machine-readable code** (`USER_NOT_FOUND`), an HTTP status and a message. The response is the failure envelope: `status: "failure"`, that code, the message as `msg`, the `request_id` and `trace_id`, and as `data` any details you attach with `With` (the list of violations for a validation error). Successes use the same envelope with `status: "success"`, `code: "OK"` and the value in `data`. An error that is not an `*errs.Error` becomes a 500 with no detail leaked. The codes are part of the compatibility promise ([Stability](../reference/stability.md)); the messages are for people.

### Dependency injection and configuration

```java
@Service class Greeter { Greeter(Clock clock) {...} }
@Configuration class Clocks { @Bean Clock clock() { return Clock.systemUTC(); } }
@ConfigurationProperties("heartbeat") record Heartbeat(Duration interval, String greeting) {}
```

Graft (`e2e/greeter.go`):

```go
type Clock interface{ Now() time.Time }
type systemClock struct{}

func NewGreeter(c Clock, log *slog.Logger) *Greeter { return &Greeter{c, log} }

type HeartbeatConfig struct {
	Interval time.Duration `default:"5s" validate:"min=100ms"`
	Greeting string        `default:"world"`
}

func GreeterModule() graft.Module {
	return graft.NewModule("greeter",
		graft.ProvideAs[Clock](func() systemClock { return systemClock{} }),
		graft.ProvideConfig[HeartbeatConfig]("heartbeat"),
		graft.Provide(NewGreeter, NewHeartbeat),
		graft.OnStart(func(context.Context) error { ...; return nil }),
	)
}
```

- A **module** is a named group of providers, hooks and routes that you add to `graft.Run(...)`. It replaces component scanning: nothing is found by looking at the classpath, so what runs is what the list says.
- **Providers are plain constructors.** No framework types, no annotations; the constructor's parameters are its dependencies, matched by type. A missing dependency or a cycle fails at startup, and `graft generate` checks the wiring it can see in your source at build time, with a `file:line` error.
- **Order matters in two places:** list `otel.Module()` first (tracing is on before the first request) and `db.Module(...)` before `web.Module()` (connected and migrated before serving).
- **Configuration layers** are, lowest to highest: struct-tag defaults, `config.yaml`, `config-{profile}.yaml`, `.env`, environment variables (`<APPNAME>_<SECTION>_<KEY>`, the app name upper-cased), command-line flags (`--section.key=value`). `graft doctor` and `/_graft/config` show which source won for each value, and a field tagged `secret:"true"` is masked and never appears in an error message. A value can reference a secret manager or a mounted file instead of holding the secret (`${awssm://prod/db#password}`, `${file:///run/secrets/jwt}`): it is always masked, and a rotation reaches the running application.
- **Profiles:** `GRAFT_PROFILE`, default `prod` (secure unless you opt out; `graft dev` sets `dev`). The `prod` profile logs JSON, turns the docs off and refuses the dev UI.

### Transactions, data and caching

```java
@Transactional
public Note create(String title) { var n = notes.save(new Note(title)); audit.save(...); jobs.enqueue(...); return n; }

@Cacheable("notes") public Note get(long id) {...}
```

Graft (`e2e/notes.go`):

```go
func (s *NotesService) create(ctx context.Context, title string, body *string) (Note, error) {
	return db.Tx(ctx, s.d, func(ctx context.Context) (Note, error) {
		n := Note{Title: title, Body: body, CreatedAt: time.Now().UTC()}
		if err := s.notes.Insert(ctx, &n); err != nil {
			return Note{}, err
		}
		if err := s.audit.Insert(ctx, &AuditEntry{Action: "created", NoteID: n.ID, CreatedAt: n.CreatedAt}); err != nil {
			return Note{}, err
		}
		// Enqueued in the same transaction: the job exists only if the note does.
		if _, err := NoteCreatedJob.Enqueue(ctx, s.jobs, NoteCreated{NoteID: n.ID, Title: n.Title}); err != nil {
			return Note{}, err
		}
		// ... the sample also publishes an outbox event here, in the same transaction
		db.AfterCommit(ctx, func(ctx context.Context) { s.log.InfoContext(ctx, "note created", "id", n.ID, "title", n.Title) })
		return n, nil
	})
}

func (s *NotesService) get(ctx context.Context, id int64) (Note, error) {
	return s.cache.GetOrLoad(ctx, id, func(ctx context.Context) (Note, error) {
		n, err := s.notes.FindByID(ctx, id)
		if db.IsNotFound(err) {
			return Note{}, ErrNoteNotFound.With("id", id) // errors are never cached
		}
		return n, err
	})
}
```

- **The transaction is explicit and travels in the `ctx`.** Any repository call made with that `ctx` joins it; a call made with a different context does not. There is no proxy deciding this from an annotation, so there is also no "self-invocation does not start a transaction" trap. Returning an error rolls back; so does a panic (it is re-raised after the rollback).
- **Nested `db.Tx(..., db.Nested())` is a savepoint**, so you can tell exactly which item broke a batch (`NotesService.createMany`).
- **Jobs and outbox events are enqueued in the same transaction**, so they exist if and only if the data does. This is the usual reason teams add a hand-written outbox to Spring services; here it is the default shape.
- **Caching is a typed value you call**, not an interceptor. Invalidate after commit (`db.AfterCommit`), not inside the transaction, so a rolled-back delete does not evict.
- **Nullable columns are pointers** (`Body *string`); columns map to fields by name (`CreatedAt` to `created_at`).

### Security

```java
@PreAuthorize("hasAuthority('SCOPE_users:write')") @DeleteMapping("/{id}") ...
```

```go
web.Delete(api, "/users/{id}", web.Endpoint[GetUserReq, web.Empty]{
	Fails: []*errs.Error{ErrUserNotFound}, Auth: web.Scopes("users:write"), ...
})
```

`Auth` is a declaration on the endpoint: `web.Authenticated()` (any valid login) or `web.Scopes("a", "b")` (every listed scope or role). It is enforced as a 401 or 403 by the security module, and it appears in the generated docs. **An endpoint that declares `Auth` while no security module is installed makes startup fail**, and credentials that are present but invalid are a 401 even on open endpoints. The default access policy is `authenticated` (deny-by-default, like Spring Security): mark an open endpoint `Public: true`, or set `security.default_access: public` to opt out for the whole service.

Conditions combine like Spring's `hasRole`/`hasAnyAuthority`: `web.Scopes("orders:read", "orders:write")` needs all, `web.AnyScopes(...)` needs one, `web.Roles(...)`/`web.AnyRoles(...)` do the same for roles, and `.Via("jwt", "apikey")` limits which authenticators may call the endpoint (anyone else authenticated gets 403). Chain them: `web.Scopes("orders:read").AnyRoles("admin", "support").Via("jwt")`.

Roles are plain strings (`admin`); permissions are `resource:action` (`orders:read`). Define them once with `security.WithCatalog(security.NewCatalog().Roles("admin").Permissions("orders:read"))`, and startup fails if an endpoint uses a name that is not defined (the typo that would otherwise lock everyone out). Where a caller's roles and permissions come from is yours to decide per authenticator: `security.WithSource("apikey", auth, grants)` pairs an authenticator with a `GrantResolver` (a database, a provider); the built-in `jwt` source reads token claims unless you set `WithJWTGrants`. See `e2e/security.go`.

### Testing

```java
@SpringBootTest @AutoConfigureMockMvc class UserApiTest { @Autowired MockMvc mvc; ... }
```

```go
app := test.Start(t, append(appOptions(), test.Config(map[string]any{...}))...)
app.POST("/api/v1/users").JSON(map[string]any{"name": "Ada Lovelace", "email": "ada@example.com"}).ExpectStatus(201)
app.GET("/api/v1/users/999").ExpectStatus(404).ExpectError("USER_NOT_FOUND")
```

`test.Start` boots the real application in-process (no port, a throwaway database), cleans up, and **fails the test if goroutines leak**. `Response.ExpectContract()` checks a response against the endpoint's own declaration (a status it lists, a body of the declared shape); `e2e/harness_test.go` crawls every parameterless GET that way. For a test double, pass `graft.Override(...)`, `graft.OverrideAs[Interface](...)` or `graft.OverrideValue(...)` as an option; it replaces the provider.

## 4. What does not carry over

Read this before estimating a migration.

- **No ORM.** There are no entities, no lazy loading, no dirty checking, no derived query methods (`findByEmailAndActiveTrue`), no JPQL or Criteria API. `db.Repository` gives you CRUD and paging; anything else is SQL you write (`QueryOne` and friends) mapped into your structs. JPA-heavy code is the largest rewrite. Relationships become explicit queries and joins.
- **No AOP and no proxies.** `@Transactional`, `@Cacheable`, `@Retryable`, `@Async`, `@Secured` and custom aspects have no annotation form. Each becomes a call or a declaration (see the map), and cross-cutting behaviour is middleware (`router.Use(...)`) or a wrapper you write.
- **No component scanning, no classpath conditions** (`@ConditionalOnClass`). Which modules run is decided by the list in `main`. Conditions on configuration and on the container exist as an explicit wrapper instead of an annotation: `graft.When(graft.Property("cache.enabled", "true"), cache.Module())`, with `graft.Profiles`, `graft.Missing[T]` (`@ConditionalOnMissingBean`), `graft.Present[T]`, `Not`, `AllOf` and `AnyOf`; `graft doctor` shows which groups applied. The common case, picking an implementation by property (cache, database, broker), is built in: `cache.driver`, `database.driver`, `messaging.driver` select among the drivers you register, with named instances for more than one.
- **Spring Security's feature set, partly.** Provided: JWT/JWKS/OIDC verification, opaque-token introspection, API keys, Basic, sessions with CSRF (and a concurrent-session limit), remember-me, mutual-TLS client certificates, pre-authenticated gateway headers, magic links, OAuth2/OIDC login and an OAuth2 client (`security/oauth2`), passkeys (`security/webauthn`), a minimal authorization server (`security/authserver`), bcrypt/Argon2id (`security/passwordx`), role/scope checks per endpoint, CORS and rate limits. Not provided: form login, method security with SpEL (`@PreAuthorize`), a `UserDetailsService` (your `IdentityMapper` does that job), SAML, LDAP. Most of these new pieces are `Experimental:` / pre-1.0.
- **No view layer.** No Thymeleaf or other server-side template rendering. Graft is for APIs; static files and single-page apps are served with `web.Static` (see the map).
- **Spring Cloud, partly.** Secrets from Vault, AWS, GCP and Azure are built in (see the map). There is no config server, service discovery, gateway or Hystrix-style dashboard: resilience patterns and outbound HTTP exist; discovery and config distribution are your platform's job (Kubernetes, Consul, ...).
- **No reactive stack.** Go's concurrency replaces WebFlux; a handler simply blocks on its goroutine.
- **OpenAPI is an export, not the source.** Graft's own descriptor (`graft.api/v1`, a superset of what OpenAPI expresses) drives the docs site; an OpenAPI 3 document is offered for download from the docs (`server.docs.collection`) and written by `graft export openapi` (3.0 or 3.1, with `--check` to keep a committed copy fresh in CI), for gateways, generators, Postman and other tools.
- **No bytecode-level extras:** no agent, no hot reload of a running JVM (`graft dev` rebuilds and swaps the process), no JMX.
- **No client SDK generation** (deliberately deferred; generate one from `graft export openapi` with the OpenAPI tooling you already use). A mock server needs no generation: `graft mock` serves the API from its description, with example responses and declared errors.

## 5. Things that will bite a Spring developer

1. **Pass the `ctx`.** Request scope, the transaction, the tenant, the trace and the request id all live in the `context.Context`. A helper that drops it (calls the repository with `context.Background()`) silently runs outside the transaction and loses the trace. In Spring `ThreadLocal`s hid this; Go makes you carry it.
2. **Run `graft generate`.** Binders and validators are generated as plain Go. A request type the generator cannot translate stays on the reflective path (same behaviour, slower) and is reported. `graft generate --check` fails CI when the file is stale, and a file written by a different generator version fails the build rather than misbehaving.
3. **Errors are values you return**, not exceptions you throw. Unchecked exceptions that "just bubble up" become explicit `if err != nil` at each step. A panic in a handler is recovered into a 500 that leaks no detail, but treat it as a bug, not a control-flow tool. (Inside `db.Tx` a panic rolls the transaction back and is re-raised.)
4. **Zero values.** An absent JSON field and a field set to `0` are different things in the request but the same in a plain struct; use `web.Query[T]`'s `.Set` flag or a pointer when the difference matters (`e2e/params.go`).
5. **Nothing is shared by default.** Beans are singletons because you provided them once; per-request state is created in the handler or read from the context.
6. **Concurrency is yours.** The server is concurrent by construction; anything you keep in a struct field must be safe for concurrent use. `go test -race` is part of the culture; run it.
7. **Limits are coarse by default.** The HTTP server holds at most `server.max_connections` connections (10,000 by default; past it, new ones wait in the kernel queue), and WebSocket and SSE endpoints accept up to 1000 open connections each (`MaxConnections`; negative for unlimited). There is no per-client connection limit, and rate limits are per instance: put those at the load balancer. HSTS is off until you turn on `server.hsts`.

## 6. A migration path that keeps you shipping

1. **Start with the edges, not the core.** Put Graft next to the Spring service behind the same gateway and move endpoints one at a time. Read-only, low-traffic endpoints first.
2. **Freeze the contract before moving anything.** Record real request/response pairs (or the OpenAPI you already have) as contract tests, and run them against both implementations. Graft's response body (every answer wrapped in the `status`/`msg`/`code`/`data` envelope) will differ from Spring's default bodies; find out whether any client parses the old one before you route traffic, not after.
3. **Share the database, not the code.** Both services can talk to the same schema while you migrate; move the migration ownership (Flyway to embedded SQL) only when the Spring side is gone. Graft's migration files are plain SQL, so existing Flyway scripts port directly (rename to `NNN_name.up.sql`, and write the `.down.sql` you never had; `graft migrate lint` checks the result). Graft does not read Flyway's `flyway_schema_history`: its own history lives in `graft_migrations`, so plan how an existing database is taken over before cutting over (this guide does not cover baselining).
4. **Port the service layer by hand, not by translation.** The transaction boundaries, cache invalidation and the order of side effects are where behaviour hides; write them explicitly (section 3) and test them with `test.Start`.
5. **Move cross-cutting concerns once.** Authentication, request ids, metrics names and log field names (`request_id`, `trace_id`, `tenant`) are fixed by the framework; line your dashboards and alerts up with them at the start.
6. **Measure with your own traffic.** The numbers from `bench/` compare Graft with other Go frameworks on a laptop, not with a tuned JVM on your hardware. Do not plan capacity from them.

## 7. Coming from Gin, Echo or chi instead

Much of the above applies (explicit wiring, `context.Context`); the differences are smaller.

| Gin / Echo / chi | Graft |
|---|---|
| `func(c *gin.Context)` handler that binds, validates and writes | `Run func(ctx, Req) (Res, error)`: binding and validation happen before it, writing after it |
| `c.ShouldBindJSON`, struct tags (`binding:"required"`, `validate:"..."`) | `web.Body[T]` and `Fields()`; rules are checked against the real fields, not strings in tags |
| `c.JSON(404, gin.H{...})` | `return Res{}, errs.NotFound("CODE", "msg")` |
| Middleware `func(next http.Handler) http.Handler` (chi), `gin.HandlerFunc` | `web.Middleware` is `func(http.Handler) http.Handler`, so standard-library middleware works unchanged |
| Hand-wired `main` with globals or a DI library | Modules and constructor injection, with startup wiring checks |
| Swagger comments (`swaggo`) | Docs generated from the declarations and your Go doc comments |

In process, a typed Graft endpoint takes 2–3.5× less time than the same endpoint in Gin, Echo or chi; over real sockets, where the network dominates, the `net/http` frameworks are within about 10% of each other ([Benchmarks](../reference/benchmarks.md)). Those numbers are from one laptop with the load generator on the same machine.
