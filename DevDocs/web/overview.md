# Web

The HTTP layer: a server with production defaults, typed endpoints, middleware and the response envelope. `web.Module()` provides the `server` configuration, a `*web.Router` and the `*web.Server` component. **v1 API.**

```go
graft.Run(web.Module(), graft.NewModule("ping",
	web.Routes("", func(r *web.Router) {
		web.Get(r, "/ping", web.Handle(ping, web.Name("ping")))
	})))
```

How to declare routes (three styles, group defaults, `Handle`, `Routes`,
`Scope`) is in [Routing](routing.md); requests and responses have pages of
their own ([Requests](requests.md), [Responses](responses.md)). This page covers
what every endpoint declares, the middleware around it and the server's
configuration.

## Endpoint declarations

| Field / option | Effect |
|---|---|
| `Name` | Stable id used in docs, metrics and auth (`users.get`) |
| `Summary`, `Description`, `Tags` | Docs |
| `Status` | Success status (default 200, `Empty` included) |
| `Fails` | Typed errors this endpoint can return (docs, `ExpectContract`) |
| `Responses` | Other documented responses |
| `Auth` | `web.Authenticated()`, `web.Scopes(...)`/`web.Roles(...)` (all of), `web.AnyScopes(...)`/`web.AnyRoles(...)` (at least one), `.Via("jwt", ...)` (allowed authenticators); chainable. Enforced by [security](../security/overview.md), 401/403 |
| `Public` | Explicitly open even when `security.default_access: authenticated` |
| `Tenant` | `web.TenantRequired`, `TenantOptional`, `TenantNone` (default `TenantDefault` follows `tenancy.require`); enforced by [tenancy](../data/tenancy.md) |
| `Timeout` | Handler context deadline; exceeding it is 504 |
| `Idempotent` | Safe to retry (docs, tooling) |
| `StrictJSON` | Reject unknown body fields |
| `Deprecated`, `Since` | Docs |
| `MaxBodyBytes` | Body limit for this endpoint, replacing `server.max_body_bytes` up or down (uploads) |
| `Middleware` | Applied to this endpoint only |
| `Hidden` | Omit from docs (framework endpoints) |
| `Cache` | Server-side response caching: `web.CacheFor(ttl)`; see [Caching](caching.md) |
| `ETag`, `AutoETag`, `RequireIfMatch` | Conditional requests (304, 412, 428); see [Caching](caching.md#conditional-requests-etags) |
| `RateLimit` | A token bucket per caller: `web.PerMinute(n)`; see [Rate limits](rate-limits.md) |

With `web.Handle`, each field has an option of the same name (`web.Name`, `web.Timeout`, `web.Cache`, `web.RateLimit`, `web.ETagFrom`, `web.AutoETag`, `web.RequireIfMatch`, `web.Use` for middleware...).

Declaring `Auth` with no security module installed **fails closed**: requests
get 503 `AUTH_NOT_CONFIGURED` rather than being served unauthenticated.

## Middleware

`type Middleware func(http.Handler) http.Handler`.

`web.Module()` installs, in order: `RequestID`, `Tracing`, `AccessLog` (if
`server.access_log`), `Recover`, `SecureHeaders`, `BodyLimit`. Add your own at
three levels:

```go
r.Use(corsMW)                                   // root: wraps the whole server, including 404/405
api := r.Group("/api", authMW)                  // group: routes registered afterwards
web.Handle(h.Get, web.Use(auditMW))             // one endpoint
web.Routes("/api", fn, web.GroupUse(auditMW))   // a group declared as a module item
```

## Compression

`server.compression: true` (or `router.Use(web.Compress(...))`, per router or group) gzips text-like responses (JSON, XML, `text/*`, JavaScript, SVG, CSV, `+json`, `+xml`) of at least 1 KiB for clients that send `Accept-Encoding: gzip`. It never touches HEAD or Range requests, responses that are already encoded, event streams, or bodiless statuses; sets `Vary: Accept-Encoding`; makes a strong ETag weak; flushes promptly when a handler flushes. Options: `CompressMinBytes`, `CompressLevel` (1 to 9, default 5), `CompressTypes`. Off by default because a reverse proxy usually compresses. Compressing a response that mixes a secret with attacker-chosen text can leak the secret through its size (BREACH): do not enable it for such endpoints.

## Configuration

| Key | Default | |
|---|---|---|
| `host`, `port` | `""`, `8080` | `port: 0` picks a free port |
| `read_header_timeout`, `read_timeout`, `write_timeout`, `idle_timeout` | 5s, 30s, 30s, 120s | All on by default |
| `request_timeout` | 30s | Handler deadline for typed endpoints without their own `Timeout`; exceeding it is a 504. `0` disables. SSE and WebSocket endpoints are exempt |
| `max_header_bytes`, `max_body_bytes` | 1 MiB, 1 MiB | |
| `shutdown_delay` | `0s` | Wait after going unready, before closing listeners |
| `access_log` | `true` | |
| `disabled` | `false` | Build the router, do not listen (tests) |
| `max_connections` | 10000 | Open TCP connections across the server; past it, new ones wait in the kernel queue. `0` is unlimited |
| `context_path` | `""` | Prefix for every application route (`/myapp`); framework routes (`/healthz`, `/_graft/...`) keep their paths |
| `compression` | `false` | gzip for text-like responses (see [Compression](#compression)) |
| `hsts.*` | off | `Strict-Transport-Security` on HTTPS responses; turn it on only when the site is HTTPS-only |
| `docs.*` | off | Graft Docs, see [API documentation](api-docs.md) (`docs.enabled: true` turns them on) |

Every key with its type, default and rules is in the [configuration reference](../reference/configuration.md#server).

`write_timeout` also bounds streaming responses; extend it per stream with
`http.NewResponseController(w).SetWriteDeadline`.
