# Security

Authentication, authorization, CORS and rate limiting. `security.Module()` installs a guard that authenticates the caller, enforces the access each endpoint declares, and puts the identity in the request context. **v1 API.**

```go
graft.Run(web.Module(), security.Module(), UsersModule())

// in a handler or service
id, ok := graft.IdentityFrom(ctx)   // id.Subject, id.Roles, id.Scopes, id.Source
```

Declaring `Auth` without this module fails closed (503 `AUTH_NOT_CONFIGURED`).

## Declaring access

On the endpoint (or a group, see [Routing](../web/routing.md)):

```go
web.Handle(h.Delete, web.Auth(web.Authenticated()))            // any valid login
web.Handle(h.Delete, web.Auth(web.Scopes("users:write")))      // needs every scope listed
web.Handle(h.Login,  web.Public())                             // open even if the default is "authenticated"
```

Results: no/invalid credentials **401**, a source the endpoint does not allow
or a missing scope/role **403**, a permission lookup that failed **503**. A bad
token is a 401 even on open endpoints. A forged token never degrades to
anonymous.

Default for endpoints that declare nothing is `security.default_access`:
`authenticated` (the default: deny by default; mark open endpoints `Public`)
or `public` (opt out: set `default_access: public`).

### Roles, permissions and conditions

**Roles** are plain strings (`admin`). **Permissions** (scopes) have the form
`resource:action` (`orders:read`, `users:write`). A requirement is built from
these parts, which combine with **AND** (all must hold):

| Declaration | Holds when the caller... |
|---|---|
| `web.Scopes("a:r", "a:w")` | has **every** listed permission |
| `web.AnyScopes("a:w", "a:x")` | has **at least one** of them |
| `web.Roles("admin", "support")` | has **every** listed role |
| `web.AnyRoles("admin", "support")` | has **at least one** of them |
| `.Via("jwt", "apikey")` | was authenticated by **any one** of these sources |

They chain, and every method returns a copy (a shared `var` is never changed):

```go
web.Scopes("orders:read").AnyScopes("orders:write", "orders:admin")  // read AND (write OR admin)
web.Scopes("orders:read").AnyRoles("admin", "support").Via("jwt")    // permission AND role, from a login only
web.Roles("admin").AndScopes("audit:read")                           // AndScopes / AndRoles chain "all of"
```

`AuthSpec.String()` renders the expression (`orders:read AND (orders:write OR
orders:admin) via jwt`); Graft Docs shows the same text on each endpoint.
`Via` is any-of only: one request is authenticated by exactly one source, so
"all of these sources" could never hold. There is no OR *across* categories
(`admin` role OR `orders:write` permission); decide that in a `Policy`.

### Defining the valid names: the catalog

```go
security.Module(security.WithCatalog(
	security.NewCatalog().
		Roles("admin", "support").
		Permissions("orders:read", "orders:write", "users:write"),
))
```

With a catalog registered, **startup fails** if any endpoint declares a role or
permission that is not defined, a permission that is not `resource:action`, a
source that is not registered, or an empty `AnyScopes()`/`AnyRoles()`/`Via()`.
Every problem is listed at once, with a suggestion:

```
security: invalid access declarations:
  - orders.get: unknown permission "order:read" (did you mean "orders:read"?)
  - admin.purge: unknown role "admn" (did you mean "admin"?)
```

Also with a catalog, permissions and roles are separate namespaces. Without
one nothing is validated and (as before) a role satisfies a scope of the same
name, so adopt the catalog to get strict checking. `security.Catalog` is an
interface (`Load(ctx) (CatalogData, error)`, called once at startup), so the
names can also come from a database: `security.CatalogFunc(...)`. There is no
YAML for roles or permissions. gRPC methods are not checked at startup (an
unknown name there never matches, so the call gets 403).

## Configuration

```yaml
security:
  default_access: authenticated
  jwt:
    secret: ${JWT_SECRET}              # HS256/384/512, min 32 chars
    # or verify an identity provider:
    jwks_url: https://idp/.well-known/jwks.json
    issuer: https://idp/
    audience: [my-api]                 # REQUIRED with jwks/oidc (or allow_any_audience: true)
    roles_claim: roles                 # dotted path ok: realm_access.roles
    scopes_claim: scope                # string (space separated) or array
    leeway: 30s
    require_expiry: true
  oidc:
    issuer: https://idp/               # JWKS found by discovery
  cors:
    allowed_origins: [https://app.example.com]   # empty disables CORS
    allow_credentials: false
  rate_limit:
    enabled: true
    requests_per_second: 20
    burst: 40
    trust_proxy_header: true
    proxy_hops: 1
```

JWTs larger than 16 KiB, with an out-of-range `exp`/`nbf`, or signed with an RSA
key under 2048 bits are rejected. `alg: none` is never accepted.

`jwt.secret` can come from a secret manager (`secret: ${awssm://prod/shop/jwt}`,
see [Secrets](secrets.md)). When it is rotated, new tokens are signed and
verified with the new secret, and tokens signed with the previous one stay
accepted for `secrets.rotation_grace` (5m), so tokens issued just before are not
cut off. Issuers from `sec.Issuer(ttl)` follow the rotation; one built with
`security.NewIssuer` keeps the secret it was given.

## Extra authorization: policies

Rules that depend on the request (ownership, ABAC, tenant checks), run after
authentication, the source check and the role/scope check:

```go
security.Module(security.WithPolicy(func(r *http.Request, id graft.Identity, a web.Access) error {
	if a.Endpoint == "orders.get" && !ownsOrder(id, r.PathValue("id")) {
		return errs.Forbidden("NOT_YOUR_ORDER", "not your order")
	}
	return nil
}))
```

## Middleware without the module

`security.CORS(cfg)` and `security.RateLimit(cfg)` return `web.Middleware`, and
`security.WithHTTPClient(c)` swaps the client used for JWKS/OIDC fetches. Rate
limiting is a per-client-IP token bucket (IPv6 per /64); health and metrics
paths are exempt by default. Behind a proxy, set `trust_proxy_header` and
`proxy_hops` correctly or clients can spoof their address.

Per-endpoint limits (`Endpoint.RateLimit: web.PerMinute(5)`, see
[Rate limits per endpoint](../web/rate-limits.md)) are enforced by the module's guard
with the same client-IP rules, keyed by identity for signed-in callers.

## Related

[tenancy](../data/tenancy.md) binds a login to a tenant; [web](../web/overview.md#endpoint-declarations)
lists the endpoint declarations.
