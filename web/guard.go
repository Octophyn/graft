package web

import (
	"net/http"
)

// TenantMode says whether an endpoint belongs to a tenant. It is declared on the
// endpoint (Endpoint.Tenant) and enforced by the tenancy module.
type TenantMode uint8

const (
	// TenantDefault follows the application's default (tenancy.require).
	TenantDefault TenantMode = iota
	// TenantRequired: a request without a tenant is refused (400).
	TenantRequired
	// TenantOptional: the tenant is attached when the request names one.
	TenantOptional
	// TenantNone: the endpoint is not tenant-scoped (login, health, public
	// catalogue); a tenant in the request is ignored.
	TenantNone
)

func (m TenantMode) String() string {
	switch m {
	case TenantRequired:
		return "required"
	case TenantOptional:
		return "optional"
	case TenantNone:
		return "none"
	}
	return "default"
}

// Access describes the access declaration of the endpoint being called.
type Access struct {
	Endpoint string     // endpoint name, or "METHOD path"
	Auth     *AuthSpec  // the declared requirement; nil if none was declared
	Public   bool       // the endpoint is explicitly open (Endpoint.Public)
	Tenant   TenantMode // whether the endpoint is tenant-scoped
	// RateLimit is the endpoint's declared limit (Endpoint.RateLimit), nil if
	// none; a guard enforces it per caller (see RateLimitSpec).
	RateLimit *RateLimitSpec
}

// Guard decides whether a request may reach an endpoint. The security module
// installs one; it authenticates the caller, enforces the declared Auth and
// returns the request with the caller's identity attached to its context.
//
// A returned error is rendered as a failure envelope, so return *errs.Error
// (Unauthorized, Forbidden) for the right status.
type Guard interface {
	Authorize(r *http.Request, a Access) (*http.Request, error)
}

type guardBox struct{ g Guard }

// SetGuard installs the access guard for every endpoint on this router.
func (r *Router) SetGuard(g Guard) {
	r.core.base.Store(&guardBox{g})
	r.core.recompose()
}

// WrapGuard adds a layer around the guard: it receives the installed guard (nil
// if there is none) and returns the guard to use. Layers apply in the order they
// were added, and independently of whether SetGuard comes before or after, so
// modules can stack (tenancy wraps security) without caring about module order.
// A layer must not let a request through that the inner guard would refuse, and
// must refuse endpoints that declare Auth when there is no inner guard.
func (r *Router) WrapGuard(wrap func(inner Guard) Guard) {
	r.core.mu.Lock()
	r.core.wrappers = append(r.core.wrappers, wrap)
	r.core.mu.Unlock()
	r.core.recompose()
}

// Guard returns the effective access guard (the installed one with every layer
// around it), or nil. Other protocols (the rpc module) use it so one security
// configuration protects HTTP and gRPC alike.
func (r *Router) Guard() Guard { return r.core.loadGuard() }

// Authenticates reports whether a guard that can authenticate callers (the
// security module's) is installed, as opposed to only wrapping layers.
func (r *Router) Authenticates() bool {
	b := r.core.base.Load()
	return b != nil && b.g != nil
}

func (c *routerCore) recompose() {
	c.mu.Lock()
	defer c.mu.Unlock()
	var g Guard
	if b := c.base.Load(); b != nil {
		g = b.g
	}
	for _, w := range c.wrappers {
		g = w(g)
	}
	if g == nil {
		c.guard.Store(nil)
		return
	}
	c.guard.Store(&guardBox{g})
}

func (c *routerCore) loadGuard() Guard {
	if b := c.guard.Load(); b != nil {
		return b.g
	}
	return nil
}

// unguarded lists endpoints that declare Auth when no guard is installed:
// they would otherwise be silently open, so the server refuses to start.
func (r *Router) unguarded() []string {
	if r.Authenticates() {
		return nil
	}
	var out []string
	for _, rt := range r.Routes() {
		if rt.Auth != nil {
			out = append(out, endpointLabel(rt))
		}
	}
	return out
}

func endpointLabel(rt Route) string {
	if rt.Name != "" {
		return rt.Name
	}
	return rt.Method + " " + rt.Pattern
}
