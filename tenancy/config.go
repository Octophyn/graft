package tenancy

// Config is the "tenancy" configuration section.
//
//	tenancy:
//	  require: true               # endpoints that do not say otherwise need a tenant
//	  header: X-Tenant
//	  subdomain: example.com      # acme.example.com is tenant "acme"
//	  claim: tenant               # the identity claim that binds a login to a tenant
//	  strict: true                # tenants must be declared: tenants.<id>.active: true
//	  cross_tenant_roles: [support]
//
//	tenants:
//	  acme:
//	    active: true
//	    payments:                 # overrides for the "payments" settings section (see Settings)
//	      limit: 500
type Config struct {
	// Require makes every endpoint that does not declare its own Tenant mode
	// (web.Endpoint.Tenant) need a tenant. Off by default, so adopting tenancy
	// is gradual; a multi-tenant service should turn it on.
	Require bool
	// Header is the request header that names the tenant (default X-Tenant).
	Header string `default:"X-Tenant"`
	// Subdomain, a base domain, also resolves the tenant from the host name:
	// with "example.com", acme.example.com is tenant "acme". The Host header is
	// used as the server received it; behind a proxy, make the proxy set it.
	Subdomain string
	// Claim is the identity claim that binds an authenticated caller to a tenant
	// (default "tenant", "" disables it). A caller bound to a tenant cannot act
	// in another: naming a different tenant is refused with 403.
	Claim string `default:"tenant"`
	// CrossTenantRoles may act in any tenant by naming it (support staff,
	// internal services). Everyone else is limited to their own.
	CrossTenantRoles []string `config:"cross_tenant_roles"`
	// AllowUnbound lets an authenticated caller whose identity carries no tenant
	// claim choose any tenant. Off by default: such a caller is refused unless a
	// membership check (WithMembership) approves it, because "logged in" does not
	// mean "member of that tenant".
	AllowUnbound bool `config:"allow_unbound"`
	// Strict requires tenants to be declared under tenants.<id>.active; an unknown
	// tenant is 404 and an inactive one 403.
	Strict bool
}
