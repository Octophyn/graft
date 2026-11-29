package tenancy

import (
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

// Module provides Config (section "tenancy") and *Tenancy, and wraps the router's
// guard so every endpoint (and every gRPC method, which shares the guard) goes
// through tenant resolution and enforcement after authentication. Install it
// after web.Module(); relative to security.Module() the order does not matter.
//
//	graft.Run(web.Module(), security.Module(), tenancy.Module(), ...)
//
// Declare what each endpoint needs with Endpoint.Tenant: web.TenantRequired,
// web.TenantOptional or web.TenantNone.
func Module(opts ...Option) graft.Module {
	return graft.NewModule("tenancy",
		graft.ProvideConfig[Config]("tenancy"),
		graft.Provide(func(cfg Config, c *config.Config) *Tenancy {
			return New(cfg, func(key string) (any, bool) { v, _, ok := c.Lookup(key); return v, ok }, opts...)
		}),
		graft.Invoke(func(t *Tenancy, r *web.Router) { r.WrapGuard(t.Wrap) }),
	)
}
