// Package tenancy makes a service multi-tenant: it resolves the tenant of every
// request (header, subdomain or the login's own claim), puts it in the context
// where logs, jobs, messages and the data layers pick it up, and enforces the
// rules that keep tenants apart:
//
//   - an endpoint declares whether it is tenant-scoped (web.Endpoint.Tenant);
//   - a caller bound to one tenant cannot act in another;
//   - tenants can be required to exist and be active.
//
// It protects gRPC the same way, since the rpc module uses the same guard.
// Data isolation lives with the data: db.TenantColumn and db.TenantDBs,
// cache.ForTenants, and tenancy.Settings for per-tenant configuration.
package tenancy

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// The errors tenancy produces.
var (
	ErrTenantRequired     = errs.BadRequest("TENANT_REQUIRED", "this endpoint needs a tenant: none was given")
	ErrInvalidTenant      = errs.BadRequest("INVALID_TENANT", "the tenant id is not valid")
	ErrTenantMismatch     = errs.Forbidden("TENANT_MISMATCH", "your credentials belong to a different tenant")
	ErrTenantNotPermitted = errs.Forbidden("TENANT_NOT_PERMITTED", "you are not allowed to act in this tenant")
	ErrUnknownTenant      = errs.NotFound("TENANT_NOT_FOUND", "no such tenant")
	ErrTenantSuspended    = errs.Forbidden("TENANT_SUSPENDED", "this tenant is not active")
)

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidID reports whether s is acceptable as a tenant id: lowercase letters,
// digits, '-' and '_', starting with a letter or digit, at most 63 characters.
// The restriction keeps ids safe in cache keys, file names, DSNs and config keys.
func ValidID(s string) bool { return validID.MatchString(s) }

// Info describes a tenant, as a Directory knows it.
type Info struct {
	ID     string
	Name   string
	Active bool
}

// Directory says which tenants exist. The default (with tenancy.strict) reads
// tenants.<id>.active from configuration; supply your own (a database table)
// with WithDirectory. Lookup returns ErrUnknownTenant for a tenant that does not
// exist.
type Directory interface {
	Lookup(ctx context.Context, id string) (Info, error)
}

// Membership decides whether an authenticated caller who is not bound to a tenant
// (no claim) may act in the one they named. Return an *errs.Error to refuse.
type Membership func(ctx context.Context, id graft.Identity, tenant string) error

// A Resolver finds the tenant a request names. found is false when it names none.
type Resolver interface {
	Resolve(r *http.Request) (tenant string, found bool)
}

// ResolverFunc adapts a function to Resolver.
type ResolverFunc func(r *http.Request) (string, bool)

func (f ResolverFunc) Resolve(r *http.Request) (string, bool) { return f(r) }

// FromHeader resolves the tenant from a request header.
func FromHeader(name string) Resolver {
	return ResolverFunc(func(r *http.Request) (string, bool) {
		v := strings.TrimSpace(r.Header.Get(name))
		return v, v != ""
	})
}

// FromSubdomain resolves "acme" from acme.<baseDomain>. Hosts that are not a
// single label below the base domain name no tenant.
func FromSubdomain(baseDomain string) Resolver {
	suffix := "." + strings.ToLower(strings.Trim(baseDomain, "."))
	return ResolverFunc(func(r *http.Request) (string, bool) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		label, ok := strings.CutSuffix(host, suffix)
		if !ok || label == "" || strings.Contains(label, ".") {
			return "", false
		}
		return label, true
	})
}

// First tries the resolvers in order and returns the first tenant found.
func First(rs ...Resolver) Resolver {
	return ResolverFunc(func(r *http.Request) (string, bool) {
		for _, res := range rs {
			if t, ok := res.Resolve(r); ok {
				return t, true
			}
		}
		return "", false
	})
}

// Tenancy resolves and enforces tenants. Build it with the Module, or New.
type Tenancy struct {
	cfg        Config
	resolver   Resolver
	dir        Directory
	membership Membership
}

// Option customises New and Module.
type Option func(*Tenancy)

// WithResolver replaces how the requested tenant is found (default: the header
// and, when configured, the subdomain).
func WithResolver(r Resolver) Option { return func(t *Tenancy) { t.resolver = r } }

// WithDirectory supplies the tenant directory (default: configuration).
func WithDirectory(d Directory) Option { return func(t *Tenancy) { t.dir = d } }

// WithMembership supplies the check for authenticated callers that are not bound
// to a tenant by a claim.
func WithMembership(m Membership) Option { return func(t *Tenancy) { t.membership = m } }

// New builds a Tenancy from its configuration. dir may be nil to use the
// configuration-backed default.
func New(cfg Config, lookup func(key string) (any, bool), opts ...Option) *Tenancy {
	t := &Tenancy{cfg: cfg}
	for _, o := range opts {
		o(t)
	}
	if t.resolver == nil {
		rs := []Resolver{FromHeader(cfg.Header)}
		if cfg.Subdomain != "" {
			rs = append(rs, FromSubdomain(cfg.Subdomain))
		}
		t.resolver = First(rs...)
	}
	if t.dir == nil {
		t.dir = configDirectory{lookup}
	}
	return t
}

// configDirectory is the default: tenants.<id>.active in configuration.
type configDirectory struct{ lookup func(string) (any, bool) }

func (d configDirectory) Lookup(_ context.Context, id string) (Info, error) {
	v, ok := d.lookup("tenants." + id + ".active")
	if !ok {
		return Info{}, ErrUnknownTenant
	}
	active := true
	switch b := v.(type) {
	case bool:
		active = b
	case string:
		active = strings.EqualFold(b, "true") || b == "1" || strings.EqualFold(b, "yes")
	}
	name := id
	if n, ok := d.lookup("tenants." + id + ".name"); ok {
		name, _ = n.(string)
	}
	return Info{ID: id, Name: name, Active: active}, nil
}

// Wrap is the guard layer (see web.Router.WrapGuard): it runs the inner guard
// (authentication) first, then resolves and enforces the tenant.
func (t *Tenancy) Wrap(inner web.Guard) web.Guard { return &guard{t: t, inner: inner} }

type guard struct {
	t     *Tenancy
	inner web.Guard
}

var errAuthNotConfigured = errs.Unavailable("AUTH_NOT_CONFIGURED", "this endpoint requires authentication but no security module is installed")

// Authorize implements web.Guard.
func (g *guard) Authorize(r *http.Request, a web.Access) (*http.Request, error) {
	if g.inner != nil {
		var err error
		if r, err = g.inner.Authorize(r, a); err != nil {
			return r, err
		}
	} else if a.Auth != nil {
		return r, errAuthNotConfigured // fail closed: a layer cannot stand in for authentication
	}
	return g.t.authorize(r, a)
}

func (t *Tenancy) authorize(r *http.Request, a web.Access) (*http.Request, error) {
	mode := a.Tenant
	if mode == web.TenantNone {
		return r, nil
	}
	if mode == web.TenantDefault {
		mode = web.TenantOptional
		if t.cfg.Require {
			mode = web.TenantRequired
		}
	}
	ctx := r.Context()
	id, authed := graft.IdentityFrom(ctx)

	bound := ""
	if authed && t.cfg.Claim != "" {
		if v, ok := id.Claims[t.cfg.Claim].(string); ok {
			bound = strings.ToLower(v)
		}
	}
	asked, found := t.resolver.Resolve(r)
	asked = strings.ToLower(strings.TrimSpace(asked))

	tenant := asked
	switch {
	case found && !ValidID(asked):
		return r, ErrInvalidTenant
	case bound != "" && !ValidID(bound):
		return r, ErrInvalidTenant // a token with a malformed tenant claim is not trusted
	case bound != "" && (!found || asked == bound):
		tenant = bound // the login names the tenant; no need to ask
	case bound != "" && found && asked != bound:
		if !t.crossTenant(id) {
			return r, ErrTenantMismatch
		}
	case authed && found && !t.cfg.AllowUnbound && !t.crossTenant(id):
		// Logged in, but nothing says this caller belongs to the tenant it named.
		if t.membership == nil {
			return r, ErrTenantNotPermitted
		}
		if err := t.membership(ctx, id, asked); err != nil {
			return r, err
		}
	}
	if tenant == "" {
		if mode == web.TenantRequired {
			return r, ErrTenantRequired
		}
		return r, nil
	}
	if t.cfg.Strict {
		info, err := t.dir.Lookup(ctx, tenant)
		if err != nil {
			return r, err
		}
		if !info.Active {
			return r, ErrTenantSuspended
		}
	}
	return r.WithContext(graft.WithTenant(ctx, tenant)), nil
}

func (t *Tenancy) crossTenant(id graft.Identity) bool {
	return slices.ContainsFunc(t.cfg.CrossTenantRoles, func(role string) bool { return id.HasRole(role) || id.HasScope(role) })
}

// Require returns the tenant in ctx, or ErrTenantRequired when there is none:
// the check for code that must never run without one.
func Require(ctx context.Context) (string, error) {
	if t := graft.TenantFrom(ctx); t != "" {
		return t, nil
	}
	return "", ErrTenantRequired
}
