package web

import (
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft/errs"
)

// Route describes a registered route, for diagnostics and (later) API docs.
//
// Experimental: fields may be added or changed; Router.Describe gives the stable, documented description of the API.
type Route struct {
	Method      string // empty = any method
	Pattern     string // path pattern, without method (includes group prefix)
	Name        string
	Summary     string
	Description string
	Tags        []string
	Status      int          // success status (typed endpoints)
	Req, Res    reflect.Type // nil for plain handlers
	Stream      *StreamSpec  // set for SSE and WebSocket endpoints

	Returns    []Response // additional documented responses
	Fails      []*errs.Error
	Auth       *AuthSpec // nil = no auth declared
	Deprecated *Deprecation
	Since      string
	Version    string // set for routes registered through Router.Version
	Timeout    time.Duration
	Idempotent bool
	RateLimit  *RateLimitSpec // see Endpoint.RateLimit
	// Cache is the endpoint's response cache, nil if none (see Endpoint.Cache).
	//
	// Experimental: response caching may change in a minor release.
	Cache     *CacheSpec
	Public    bool // explicitly open (see Endpoint.Public)
	Tenant    TenantMode
	Generated bool // bound and validated by generated code rather than reflection
	Internal  bool // framework routes (docs); omitted from the descriptor

	plan *inputPlan     // compiled request model, for the descriptor
	docs []ResponseInfo // from the Res type's Describer, if it has one
}

// Response documents one HTTP response of an endpoint (see Resp).
type Response struct {
	Status      int
	Type        reflect.Type
	Description string
}

// AuthSpec records the declared authentication requirement. Enforcement is
// done by the security module; the declaration is what docs and tooling read.
//
// The conditions combine with AND: the caller must come through one of Sources
// (when set), hold every one of Scopes, at least one of ScopesAny (when set),
// every one of Roles, and at least one of RolesAny (when set). Build one with
// Scopes, Roles, AnyScopes, AnyRoles or Via and chain the methods:
//
//	web.Scopes("orders:read").AnyRoles("admin", "support").Via("jwt")
type AuthSpec struct {
	// Scopes are permissions ("orders:read") the caller must all hold.
	Scopes []string `json:"scopes,omitempty"`
	// ScopesAny are permissions of which the caller must hold at least one.
	ScopesAny []string `json:"scopes_any,omitempty"`
	// Roles are roles the caller must all hold.
	Roles []string `json:"roles,omitempty"`
	// RolesAny are roles of which the caller must hold at least one.
	RolesAny []string `json:"roles_any,omitempty"`
	// Sources names the authenticators allowed to call the endpoint (any of
	// them). A caller authenticated by another source gets a 403. Empty means
	// the security module's default sources.
	Sources []string `json:"sources,omitempty"`

	empty []string // any-lists declared with no entries: a startup error
}

// Deprecation marks an endpoint as deprecated.
//
// A deprecated endpoint answers with a Deprecation header, plus Sunset when a
// Sunset date is set and a successor-version Link when a Replacement is set.
// Since and Sunset are dates in "2006-01-02" or RFC 3339 form (an HTTP-date is
// accepted too); one that does not parse panics when the endpoint is registered.
type Deprecation struct {
	// Since is when the endpoint was deprecated. Empty sends "Deprecation: true".
	Since string `json:"since,omitempty"`
	// Sunset is when the endpoint will be removed. See Router.EnforceSunset.
	Sunset string `json:"sunset,omitempty"`
	// Replacement is the successor: an endpoint name or a path. A value starting
	// with "/" is sent as a Link header.
	Replacement string `json:"replacement,omitempty"`
}

type routerCore struct {
	guard    atomic.Pointer[guardBox] // the effective guard: base with the wrappers around it
	base     atomic.Pointer[guardBox] // what SetGuard installed
	wrappers []func(Guard) Guard
	mux      *http.ServeMux
	mu       sync.Mutex
	routes   []Route
	global   []Middleware

	contextPath string // prepended to application routes (see Config.ContextPath)

	requestTimeout time.Duration // default handler deadline; 0 = none (see Config.RequestTimeout)

	// The server's timeouts, which a streamed web.Multipart body extends while it
	// is read (0 = unknown: the router is not served by the web module's server).
	readTimeout, writeTimeout time.Duration

	enforceSunset atomic.Bool      // see Router.EnforceSunset
	now           func() time.Time // clock for sunset checks; nil = time.Now

	// Response cache (see Endpoint.Cache): the store, the generation of each
	// endpoint's entries, and endpoint names to their pattern.
	respMu    sync.Mutex
	respStore ResponseStore
	respGens  map[string]genEntry
	respNames map[string]string

	ext   atomic.Pointer[extensions] // encoders and filters; nil until one is registered
	extMu sync.Mutex

	// Long-lived responses (SSE streams, WebSocket sessions) end when the server
	// starts shutting down, and the server waits for them.
	closing   chan struct{}
	closeOnce sync.Once
	streams   sync.WaitGroup
	log       *slog.Logger // for failures nobody else can report (a WebSocket session ending in error)
}

// Router registers typed endpoints (web.Get, web.Post, ...) on a Go 1.22+
// ServeMux. There is deliberately no raw-handler registration: every route is
// a typed declaration, so binding, validation and docs always agree.
// Groups share the same mux; middleware added to a group applies to routes
// registered on that group afterwards. Middleware added to the root router
// via Use wraps the entire server (including 404/405 responses).
type Router struct {
	core   *routerCore
	prefix string
	mw     []Middleware
	root   bool

	defaults scopeDefaults // inherited by endpoints and sub-groups; see Scope
}

// NewRouter returns an empty router with no middleware. Most apps get one
// from Module(), which installs the production defaults.
func NewRouter() *Router {
	core := &routerCore{mux: http.NewServeMux(), closing: make(chan struct{})}
	r := &Router{core: core, root: true}
	core.mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) { core.fallback(w, req) })
	return r
}

// Use adds middleware. On the root router it is global; on a group it applies
// to routes registered afterwards.
func (r *Router) Use(mw ...Middleware) {
	if r.root {
		r.core.global = append(r.core.global, mw...)
		return
	}
	r.mw = append(r.mw, mw...)
}

// Group returns a sub-router with a path prefix and extra middleware.
func (r *Router) Group(prefix string, mw ...Middleware) *Router {
	return &Router{
		core:   r.core,
		prefix: r.prefix + strings.TrimRight(prefix, "/"),
		mw:     append(append([]Middleware(nil), r.mw...), mw...),

		defaults: r.defaults.clone(),
	}
}

func (r *Router) handle(pattern string, h http.Handler, meta *Route) {
	method, path := splitPattern(pattern)
	path = r.prefix + path
	if r.core.contextPath != "" && !frameworkPath(path) {
		path = r.core.contextPath + path
	}
	for i := len(r.mw) - 1; i >= 0; i-- {
		h = r.mw[i](h)
	}
	full := path
	if method != "" {
		full = method + " " + path
	}
	inner := h
	h = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		recordRoute(w, full)
		inner.ServeHTTP(w, req)
	})
	r.core.mux.Handle(full, h)
	r.core.mu.Lock()
	route := Route{}
	if meta != nil {
		route = *meta
	}
	route.Method, route.Pattern = method, path
	r.core.routes = append(r.core.routes, route)
	r.core.mu.Unlock()
}

// Routes returns the registered routes.
func (r *Router) Routes() []Route {
	r.core.mu.Lock()
	defer r.core.mu.Unlock()
	return append([]Route(nil), r.core.routes...)
}

// Handler returns the full http.Handler: global middleware around the mux.
func (r *Router) Handler() http.Handler {
	var h http.Handler = r.core.mux
	for i := len(r.core.global) - 1; i >= 0; i-- {
		h = r.core.global[i](h)
	}
	core := r.core
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h.ServeHTTP(w, core.withMappers(req)) // outermost, so global middleware sees the mappers too
	})
}

// ServeHTTP makes Router usable as an http.Handler (tests, embedding).
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.Handler().ServeHTTP(w, req) }

func splitPattern(p string) (method, path string) {
	if m, rest, ok := strings.Cut(p, " "); ok {
		return m, strings.TrimLeft(rest, " ")
	}
	return "", p
}

var probeMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

// fallback answers unmatched requests with a failure envelope: 405 + Allow when the
// path exists under other methods, 404 otherwise. This is the cold path.
func (c *routerCore) fallback(w http.ResponseWriter, r *http.Request) {
	var allow []string
	for _, m := range probeMethods {
		probe := r.Clone(r.Context())
		probe.Method = m
		if _, pat := c.mux.Handler(probe); pat != "" && pat != "/" {
			allow = append(allow, m)
		}
	}
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
		WriteError(w, r, errs.New("METHOD_NOT_ALLOWED", "method not allowed", http.StatusMethodNotAllowed, 12))
		return
	}
	WriteError(w, r, errs.NotFound("ROUTE_NOT_FOUND", "no route matches "+r.URL.Path))
}

func defaultRouter(cfg Config, log *slog.Logger) *Router {
	r := NewRouter()
	r.core.log = log
	r.core.requestTimeout = cfg.RequestTimeout
	r.core.readTimeout, r.core.writeTimeout = cfg.ReadTimeout, cfg.WriteTimeout
	r.core.contextPath = normalizeContextPath(cfg.ContextPath)
	r.Use(requestIDAndTracing()) // RequestID then Tracing, sharing one request copy
	if cfg.AccessLog {
		r.Use(AccessLog(log))
	}
	if cfg.Compression {
		r.Use(Compress()) // outside Recover, so the envelope of a recovered panic is compressed too
	}
	r.Use(Recover(log), SecureHeaders(), BodyLimit(cfg.MaxBodyBytes))
	return r
}

// normalizeContextPath returns p with a leading "/" and no trailing one; "" and
// "/" mean no context path. A path with whitespace or pattern syntax panics.
func normalizeContextPath(p string) string {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" {
		return ""
	}
	if strings.ContainsAny(p, " \t{}?#*") {
		panic("web: server.context_path " + strconv.Quote(p) + " must be a plain path such as \"/myapp\"")
	}
	return "/" + p
}

// frameworkPath reports whether path is a well-known framework route that the
// context path does not apply to: probes, metrics, Graft Docs and /_graft tooling.
func frameworkPath(path string) bool {
	for _, p := range []string{"/healthz", "/readyz", "/startupz", "/metrics", "/_graft"} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// Handle mounts a plain http.Handler at pattern ("GET /oauth2/callback"), for
// protocol endpoints that are not typed JSON endpoints: login redirects,
// callbacks, token endpoints. It gets the group's prefix, the context path and
// the group's middleware, but no Auth is enforced and nothing appears in the
// API descriptor: the handler is responsible for its own access control.
// Write JSON answers with WriteData or WriteError so they use the envelope;
// an error the handler writes in any other format (http.Error's plain text)
// is turned into a failure envelope. JSON the handler writes itself is passed
// through untouched, for protocols whose responses are fixed by a standard
// (OAuth 2.0 token and discovery endpoints).
//
// Internal: exported for the security module's login and authorization-server
// endpoints; not part of the stable API. Application endpoints are declared
// with Get, Post and the rest.
func (r *Router) Handle(pattern string, h http.Handler) {
	if h == nil {
		panic("web: Handle(nil)")
	}
	r.handle(pattern, envelopeHandler(h), &Route{Name: pattern, Public: true, Internal: true})
}

// HandleFunc is Handle for a function.
//
// Internal: see Handle.
func (r *Router) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	r.Handle(pattern, http.HandlerFunc(h))
}
