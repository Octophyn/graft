# Multi-tenancy

Tenant resolution, enforcement and data isolation for HTTP and gRPC, in layers that each fail closed. **Pre-1.0.**

`tenancy.Module()` resolves the tenant after the security module
has authenticated the caller.

```go
graft.Run(web.Module(), security.Module(), tenancy.Module(), ...)
```

## 1. Who is the tenant?

The tenant comes from the login's own `tenant` claim, the `X-Tenant` header or
the subdomain (`acme.example.com` is tenant `acme`).

```yaml
tenancy:
  require: true                 # endpoints that do not say otherwise need a tenant
  header: X-Tenant
  subdomain: example.com
  claim: tenant                 # "" disables binding logins to tenants
  cross_tenant_roles: [support] # may name any tenant
  allow_unbound: false          # a login with no tenant claim cannot pick one
  strict: true                  # tenants must be declared: tenants.<id>.active

tenants:
  acme:   { active: true }
  globex: { active: true }
```

Rules:

- A caller bound to one tenant cannot act in another: naming a different one is
  **403 `TENANT_MISMATCH`**, whatever the route and letter case.
- A login bound to no tenant cannot pick one (`TENANT_NOT_PERMITTED`) unless a
  membership check approves it.
- Tenant ids must match `^[a-z0-9][a-z0-9_-]{0,62}$` before they reach a DSN, a
  cache key or a config key (`tenancy.ValidID`).
- With `strict`, an unknown tenant is 404 and an inactive one 403.

Each endpoint declares its mode ([Web](../web/overview.md)): `Tenant: web.TenantRequired`,
`TenantOptional` or `TenantNone`. gRPC methods declare it the same way.

### Customising

```go
tenancy.Module(
	tenancy.WithResolver(tenancy.First(tenancy.FromHeader("X-Org"), tenancy.FromSubdomain("example.com"))),
	tenancy.WithMembership(func(ctx context.Context, id graft.Identity, tenant string) error { /* check a table */ return nil }),
	tenancy.WithDirectory(myDirectory),   // Lookup(ctx, id) (Info, error): which tenants exist
)
```

In code: `graft.TenantFrom(ctx)` (may be empty) or `tenancy.Require(ctx)` (error if none).

## 2. Where is the data?

All three models refuse to run without a tenant instead of falling back to
"everything".

| Model | How |
|---|---|
| **Shared schema** | `db.NewRepository[T, ID](d, "notes", db.TenantColumn("tenant_id"))`: every query gets the tenant, inserts are stamped, a row cannot move between tenants |
| **Database per tenant** | `db.NewTenantDBs(cfg, log, profile, migrations, ...)` with `{tenant}` in the DSN; opened and migrated on first use; `db.MaxTenants(n)` bounds it; `dbs.For(ctx)` returns that tenant's `*db.DB` |
| **Caches** | `cache.NewTenantMemory` / `NewTenantRemote` / `cache.ForTenants` namespace every key; a load is never shared across tenants |

Hand-written SQL on a tenant table is yours to scope; `db.Tenant(ctx)` gives you
the tenant.

## 3. Per-tenant configuration

```go
branding, err := tenancy.NewSettings[Branding](cfg, "branding")
b, err := branding.For(ctx)         // common section overlaid with tenants.<id>.branding
```

Validated like any config; a bad override names the tenant and the key.

## Everything else carries the tenant

Logs, jobs, messages and the outbox. Forwarding to your own services is opt-in
(`httpclient.ForwardTenant("X-Tenant")`, `rpc.WithTenantMetadata("x-tenant")`)
because a tenant id must not be sent to third parties. In tests:
`app.GET(...).Tenant("acme")`.

## Not done for you

Postgres row-level security and schema-per-tenant are not implemented; the
tenant id is not a metrics label (unbounded cardinality).
