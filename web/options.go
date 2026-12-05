package web

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/Octophyn/graft/errs"
)

// EndpointOption sets one declaration field of an endpoint built with Handle.
type EndpointOption func(*endpointMeta)

// endpointMeta mirrors the non-generic fields of Endpoint.
type endpointMeta struct {
	name, summary, description, since string
	tags                              []string
	status                            int
	responses                         []Response
	fails                             []*errs.Error
	auth                              *AuthSpec
	public, idempotent, strictJSON    bool
	hidden                            bool
	tenant                            TenantMode
	deprecated                        *Deprecation
	timeout                           time.Duration
	middleware                        []Middleware
	etag                              any // func(Res) string, checked in Handle
	autoETag, requireIfMatch          bool
	rateLimit                         *RateLimitSpec
	cache                             *CacheSpec
}

// Handle builds an Endpoint from a handler and options, so a method value can
// be registered without a struct literal. Req and Res are inferred from run:
//
//	web.Get(api, "/users/{id}", web.Handle(h.Get,
//	    web.Summary("Fetch a user"), web.Fails(ErrUserNotFound)))
//
// It is exactly the Endpoint literal with the same fields set.
func Handle[Req, Res any](run func(ctx context.Context, in Req) (Res, error), opts ...EndpointOption) Endpoint[Req, Res] {
	var m endpointMeta
	for _, o := range opts {
		o(&m)
	}
	return Endpoint[Req, Res]{
		Name: m.name, Summary: m.summary, Description: m.description, Tags: m.tags,
		Run:    run,
		Status: m.status, Responses: m.responses, Fails: m.fails, Auth: m.auth,
		Public: m.public, Tenant: m.tenant, Deprecated: m.deprecated, Since: m.since,
		Timeout: m.timeout, Idempotent: m.idempotent, StrictJSON: m.strictJSON,
		Middleware: m.middleware, Hidden: m.hidden,
		ETag: etagFunc[Res](m.etag), AutoETag: m.autoETag, RequireIfMatch: m.requireIfMatch, RateLimit: m.rateLimit, Cache: m.cache,
	}
}

func etagFunc[Res any](f any) func(Res) string {
	if f == nil {
		return nil
	}
	fn, ok := f.(func(Res) string)
	if !ok {
		panic(fmt.Sprintf("web: ETagFrom: the function takes %T, but the endpoint returns %s", f, reflect.TypeFor[Res]()))
	}
	return fn
}

// ETagFrom is Endpoint.ETag for Handle: the response's entity tag, from the
// value the handler returns. Its type must match the endpoint's response type
// (checked when the endpoint is built).
func ETagFrom[Res any](f func(Res) string) EndpointOption {
	return func(m *endpointMeta) { m.etag = f }
}

// AutoETag is Endpoint.AutoETag for Handle.
func AutoETag() EndpointOption { return func(m *endpointMeta) { m.autoETag = true } }

// RequireIfMatch is Endpoint.RequireIfMatch for Handle.
func RequireIfMatch() EndpointOption { return func(m *endpointMeta) { m.requireIfMatch = true } }

// Name sets Endpoint.Name.
func Name(s string) EndpointOption { return func(m *endpointMeta) { m.name = s } }

// Summary sets Endpoint.Summary.
func Summary(s string) EndpointOption { return func(m *endpointMeta) { m.summary = s } }

// Description sets Endpoint.Description.
func Description(s string) EndpointOption { return func(m *endpointMeta) { m.description = s } }

// Tags adds docs tags.
func Tags(tags ...string) EndpointOption {
	return func(m *endpointMeta) { m.tags = append(m.tags, tags...) }
}

// Status sets the success status code.
func Status(code int) EndpointOption { return func(m *endpointMeta) { m.status = code } }

// Responses documents extra responses (see Resp).
func Responses(r ...Response) EndpointOption {
	return func(m *endpointMeta) { m.responses = append(m.responses, r...) }
}

// Fails declares typed errors the endpoint can return.
func Fails(e ...*errs.Error) EndpointOption {
	return func(m *endpointMeta) { m.fails = append(m.fails, e...) }
}

// Auth sets the auth requirement (see Authenticated and Scopes).
func Auth(a *AuthSpec) EndpointOption { return func(m *endpointMeta) { m.auth = a } }

// Public marks the endpoint explicitly open.
func Public() EndpointOption { return func(m *endpointMeta) { m.public = true } }

// Tenant sets whether the endpoint is tenant-scoped.
func Tenant(mode TenantMode) EndpointOption { return func(m *endpointMeta) { m.tenant = mode } }

// Deprecated marks the endpoint deprecated.
func Deprecated(d Deprecation) EndpointOption { return func(m *endpointMeta) { m.deprecated = &d } }

// Since records the version that introduced the endpoint.
func Since(version string) EndpointOption { return func(m *endpointMeta) { m.since = version } }

// Timeout sets the handler context deadline; exceeding it is a 504.
func Timeout(d time.Duration) EndpointOption { return func(m *endpointMeta) { m.timeout = d } }

// Idempotent marks the endpoint safe to retry.
func Idempotent() EndpointOption { return func(m *endpointMeta) { m.idempotent = true } }

// StrictJSON rejects unknown body fields.
func StrictJSON() EndpointOption { return func(m *endpointMeta) { m.strictJSON = true } }

// Hidden omits the endpoint from Graft Docs and the API descriptor.
func Hidden() EndpointOption { return func(m *endpointMeta) { m.hidden = true } }

// Use adds middleware applied to this endpoint only.
func Use(mw ...Middleware) EndpointOption {
	return func(m *endpointMeta) { m.middleware = append(m.middleware, mw...) }
}
