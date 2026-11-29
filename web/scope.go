package web

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// scopeDefaults is what a group hands to the endpoints registered on it.
type scopeDefaults struct {
	namePrefix string
	tags       []string
	fails      []*errs.Error
	auth       *AuthSpec
	version    string
	deprecated *Deprecation
}

func (d scopeDefaults) clone() scopeDefaults {
	d.tags = slices.Clone(d.tags)
	d.fails = slices.Clone(d.fails)
	return d
}

// GroupOption configures a group made with Router.Scope or Routes.
type GroupOption func(*Router)

// GroupName makes endpoint names in the group relative: an endpoint named "get"
// in a group named "users" is published as "users.get". Endpoints without a
// Name are left alone.
func GroupName(prefix string) GroupOption {
	return func(r *Router) { r.defaults.namePrefix = prefix }
}

// GroupTags adds docs tags to every endpoint in the group.
func GroupTags(tags ...string) GroupOption {
	return func(r *Router) { r.defaults.tags = append(r.defaults.tags, tags...) }
}

// GroupFails adds typed errors to the Fails of every endpoint in the group.
func GroupFails(e ...*errs.Error) GroupOption {
	return func(r *Router) { r.defaults.fails = append(r.defaults.fails, e...) }
}

// GroupAuth sets the auth requirement of endpoints in the group that declare
// none of their own. An endpoint marked Public stays open. An endpoint that
// declares its own Auth replaces the group's requirement, except that it
// inherits the group's Sources unless it names its own.
func GroupAuth(a *AuthSpec) GroupOption {
	return func(r *Router) { r.defaults.auth = a }
}

// GroupUse adds middleware to the group, like the middleware arguments of
// Router.Group.
func GroupUse(mw ...Middleware) GroupOption {
	return func(r *Router) { r.mw = append(r.mw, mw...) }
}

// GroupDeprecated marks every endpoint in the group deprecated, except those
// that declare their own Deprecated.
func GroupDeprecated(d Deprecation) GroupOption {
	return func(r *Router) { r.defaults.deprecated = &d }
}

// Version returns a group under the path prefix "/"+version ("v1" gives
// "/v1"). Its endpoints are published with that version in the API descriptor
// and Graft Docs, and the options apply as for Scope. Versioning is by path
// only: unversioned routes are left alone, and nothing is aliased to a version.
//
//	v1 := r.Version("v1", web.GroupDeprecated(web.Deprecation{Sunset: "2027-06-30"}))
//	web.Get(v1, "/orders", ...) // GET /v1/orders
//
// An empty version, or one containing "/", panics.
func (r *Router) Version(version string, opts ...GroupOption) *Router {
	if version == "" || strings.ContainsAny(version, "/ ") {
		panic(fmt.Sprintf("web: Version(%q): need a non-empty value without \"/\" or spaces", version))
	}
	g := r.Scope("/"+version, opts...)
	g.defaults.version = version
	return g
}

// Scope is Group with options: a sub-router with a path prefix whose endpoints
// inherit tags, errors, auth and a name prefix. Groups made from the result
// inherit them in turn.
//
//	api := r.Scope("/api/v1", web.GroupTags("users"), web.GroupName("users"))
func (r *Router) Scope(prefix string, opts ...GroupOption) *Router {
	g := r.Group(prefix)
	for _, o := range opts {
		o(g)
	}
	return g
}

// withDefaults returns e with the group defaults merged in; e is not modified.
func withDefaults[Req, Res any](d scopeDefaults, e Endpoint[Req, Res]) Endpoint[Req, Res] {
	if d.namePrefix != "" && e.Name != "" {
		e.Name = d.namePrefix + "." + e.Name
	}
	if len(d.tags) > 0 {
		e.Tags = mergeUnique(d.tags, e.Tags)
	}
	if len(d.fails) > 0 {
		e.Fails = mergeUnique(d.fails, e.Fails)
	}
	if e.Deprecated == nil && d.deprecated != nil {
		e.Deprecated = d.deprecated
	}
	if e.Auth == nil && !e.Public {
		e.Auth = d.auth
	} else if e.Auth != nil && len(e.Auth.Sources) == 0 && d.auth != nil && len(d.auth.Sources) > 0 {
		e.Auth = e.Auth.Via(d.auth.Sources...) // Sources alone are inherited from the group
	}
	return e
}

func mergeUnique[T comparable](base, own []T) []T {
	out := slices.Clone(base)
	for _, v := range own {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

var routerType = reflect.TypeFor[*Router]()

// Routes is a module item that registers routes under a path prefix. fn takes
// the group router first, then any components it needs, which are injected like
// the arguments of graft.Invoke; it may return an error.
//
//	graft.NewModule("users",
//	    graft.Provide(NewUserHandlers),
//	    web.Routes("/api/v1", func(api *web.Router, h *UserHandlers) {
//	        web.Get(api, "/users/{id}", web.Handle(h.Get, web.Summary("Fetch a user")))
//	    }, web.GroupTags("users")),
//	)
//
// A fn of the wrong shape panics when the module is declared.
func Routes(prefix string, fn any, opts ...GroupOption) graft.Item {
	v := reflect.ValueOf(fn)
	if v.Kind() != reflect.Func {
		panic(fmt.Sprintf("web.Routes(%q): need a function, got %T", prefix, fn))
	}
	t := v.Type()
	if t.NumIn() == 0 || t.In(0) != routerType || t.IsVariadic() {
		panic(fmt.Sprintf("web.Routes(%q): the first parameter of %s must be *web.Router", prefix, t))
	}
	if t.NumOut() > 1 || t.NumOut() == 1 && t.Out(0) != reflect.TypeFor[error]() {
		panic(fmt.Sprintf("web.Routes(%q): %s may only return error", prefix, t))
	}
	// Same signature as fn, so the container resolves the same dependencies;
	// the root router in the first slot is swapped for the group.
	wrapped := reflect.MakeFunc(t, func(args []reflect.Value) []reflect.Value {
		root := args[0].Interface().(*Router)
		args[0] = reflect.ValueOf(root.Scope(prefix, opts...))
		return v.Call(args)
	})
	return graft.Invoke(wrapped.Interface())
}
