package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
)

// Responder lets a response type take full control of the HTTP response
// (redirects, files, custom encodings).
type Responder interface {
	Respond(w http.ResponseWriter, r *http.Request) error
}

// Endpoint is the complete typed declaration of one API operation. Req is a
// struct of web.Path/Query/Header/Cookie/Body fields (or web.Empty); Res is
// the success response (web.Empty for no body). Rules, docs and examples for
// fields live in Fields() methods on those types.
//
//	web.Get(api, "/users/{id}", web.Endpoint[GetUserReq, User]{
//	    Name:    "users.get",
//	    Summary: "Fetch a user",
//	    Run:     users.Get,
//	    Fails:   []*errs.Error{ErrUserNotFound},
//	})
//
// A bad declaration (a Path field missing from the path, a rule on the wrong
// type, a nil Run) panics at startup, never at request time.
type Endpoint[Req, Res any] struct {
	Name        string   // stable id, e.g. "users.get"
	Summary     string   // one line
	Description string   // longer text
	Tags        []string // docs grouping

	Run func(ctx context.Context, in Req) (Res, error)

	Status     int           // success status: default 200 (web.Empty answers 200 with null data)
	Responses  []Response    // extra documented responses, see Resp
	Fails      []*errs.Error // typed errors this endpoint can return
	Auth       *AuthSpec     // see Authenticated and Scopes; enforced by the security module
	Public     bool          // explicitly open, even if the application requires auth by default
	Tenant     TenantMode    // whether the endpoint is tenant-scoped; enforced by the tenancy module
	Deprecated *Deprecation
	Since      string        // version that introduced it
	Timeout    time.Duration // handler context deadline; exceeding it is 504
	Idempotent bool
	StrictJSON bool // reject unknown body fields
	// MaxBodyBytes replaces the server-wide request body limit (server.max_body_bytes)
	// for this endpoint, up or down. Raise it for uploads (see Form). Zero keeps
	// the server-wide limit.
	MaxBodyBytes int64

	Middleware []Middleware // applied to this endpoint only

	// Hidden omits the endpoint from Graft Docs and the API descriptor. It is
	// for framework endpoints (health, metrics); application routes should be
	// documented.
	Hidden bool

	// ETag gives the response's entity tag, typically a version or
	// updated-at value of the resource (quotes are added). It is sent with
	// every successful response; a GET or HEAD whose If-None-Match matches it
	// is answered 304 Not Modified, without a body.
	ETag func(Res) string
	// AutoETag computes a weak ETag from the encoded response data for GET
	// and HEAD (when ETag is not set), with the same 304 answer. The data is
	// still produced and encoded on every request; what is saved is sending it.
	AutoETag bool
	// RateLimit limits how often each caller may call this endpoint (see
	// PerMinute): 429 RATE_LIMITED with Retry-After past it.
	RateLimit *RateLimitSpec
	// Cache serves repeated GET requests from a response cache (see CacheFor).
	//
	// Experimental: response caching may change in a minor release.
	Cache *CacheSpec
	// RequireIfMatch refuses a request without an If-Match header with 428
	// Precondition Required, before the handler runs: clients must say which
	// version they change. The handler compares it with the current version
	// (IfMatch) and returns ErrPreconditionFailed (412) when it differs.
	RequireIfMatch bool
}

// appendFails adds errs to fails, skipping codes already declared.
func appendFails(fails []*errs.Error, more ...*errs.Error) []*errs.Error {
	out := append([]*errs.Error(nil), fails...)
	for _, m := range more {
		known := false
		for _, f := range out {
			known = known || f.Code == m.Code
		}
		if !known {
			out = append(out, m)
		}
	}
	return out
}

// Resp documents an extra success response, e.g. web.Resp[Draft](202, "saved as a draft").
// Document failures with Endpoint.Fails instead: they share the failure envelope.
func Resp[T any](status int, description string) Response {
	return Response{Status: status, Type: reflect.TypeFor[T](), Description: description}
}

// Authenticated declares that any authenticated caller may use the endpoint.
func Authenticated() *AuthSpec { return &AuthSpec{} }

// Scopes declares required scopes or roles. The security module enforces
// them; docs and tooling read the declaration.
func Scopes(s ...string) *AuthSpec { return &AuthSpec{Scopes: s} }

// Get registers a typed GET endpoint.
func Get[Req, Res any](r *Router, path string, e Endpoint[Req, Res]) {
	register(r, http.MethodGet, path, e, nil)
}

// Post registers a typed POST endpoint.
func Post[Req, Res any](r *Router, path string, e Endpoint[Req, Res]) {
	register(r, http.MethodPost, path, e, nil)
}

// Put registers a typed PUT endpoint.
func Put[Req, Res any](r *Router, path string, e Endpoint[Req, Res]) {
	register(r, http.MethodPut, path, e, nil)
}

// Patch registers a typed PATCH endpoint.
func Patch[Req, Res any](r *Router, path string, e Endpoint[Req, Res]) {
	register(r, http.MethodPatch, path, e, nil)
}

// Delete registers a typed DELETE endpoint.
func Delete[Req, Res any](r *Router, path string, e Endpoint[Req, Res]) {
	register(r, http.MethodDelete, path, e, nil)
}

// register compiles a typed endpoint and adds its route. annotate, when set,
// adjusts the route metadata (streaming endpoints describe themselves with it).
func register[Req, Res any](r *Router, method, path string, e Endpoint[Req, Res], annotate func(*Route)) {
	e = withDefaults(r.defaults, e)
	where := method + " " + r.prefix + path
	fail := func(err error) { panic(fmt.Sprintf("web: %s: %v", where, err)) }
	if e.Run == nil {
		fail(fmt.Errorf("Endpoint.Run is nil"))
	}
	if !strings.HasPrefix(path, "/") {
		fail(fmt.Errorf("path must start with /"))
	}
	reqT, resT := reflect.TypeFor[Req](), reflect.TypeFor[Res]()
	plan, err := compileInput(reqT, path, e.StrictJSON)
	if err != nil {
		fail(err)
	}
	docs := describeResponse(resT)
	if resT != emptyType && len(docs) == 0 {
		if _, err := cachedDecls(deref(resT)); err != nil {
			fail(err)
		}
	}
	status := e.Status
	noBody := resT == emptyType
	if status == 0 {
		status = http.StatusOK // web.Empty too: the envelope is always sent, with null data
	}
	if len(docs) > 0 && e.Status == 0 {
		status = docs[0].Status // the response type knows its own status
	}
	_, selfValidates := any(new(Req)).(interface{ Validate() error })
	timeout, run := e.Timeout, e.Run
	if timeout == 0 {
		timeout = r.core.requestTimeout
	}
	access := Access{Auth: e.Auth, Public: e.Public, Tenant: e.Tenant, Endpoint: e.Name, RateLimit: e.RateLimit}
	if access.Endpoint == "" {
		access.Endpoint = method + " " + r.prefix + path
	}
	core := r.core
	dep := newDeprecationHeaders(e.Deprecated, fail)
	codec, hasCodec := codecFor[Req]()
	strict := e.StrictJSON
	noInput := reqT == emptyType // no parameters, no body: skip binding entirely
	maxBody := e.MaxBodyBytes
	if maxBody < 0 {
		fail(fmt.Errorf("MaxBodyBytes must not be negative"))
	}
	etagOf, autoTag, requireIfMatch := e.ETag, e.AutoETag && e.ETag == nil, e.RequireIfMatch
	if requireIfMatch {
		e.Fails = appendFails(e.Fails, ErrPreconditionRequired, ErrPreconditionFailed)
	}
	var rc *respCache[Res]
	if e.Cache != nil {
		if method != http.MethodGet {
			fail(fmt.Errorf("Cache is for GET endpoints"))
		}
		if e.Cache.TTL <= 0 {
			fail(fmt.Errorf("Cache needs a positive TTL (use web.CacheFor)"))
		}
		var zero Res
		if _, ok := any(zero).(Responder); ok || resT.Implements(reflect.TypeFor[Responder]()) {
			fail(fmt.Errorf("Cache cannot cache a result that writes its own response (%s implements Responder)", resT))
		}
		id := method + " " + r.prefix + path
		rc = &respCache[Res]{core: r.core, id: id, spec: e.Cache,
			perCaller: !e.Cache.shared && e.Auth != nil && !e.Public}
		r.core.respMu.Lock()
		if r.core.respNames == nil {
			r.core.respNames = map[string]string{}
		}
		if e.Name != "" {
			r.core.respNames[e.Name] = id
		}
		r.core.respMu.Unlock()
	}
	var local *localLimiter
	if e.RateLimit != nil {
		if e.RateLimit.Rate <= 0 || e.RateLimit.Burst < 1 {
			fail(fmt.Errorf("RateLimit needs a positive rate and burst (use web.PerMinute and the like)"))
		}
		e.Fails = appendFails(e.Fails, ErrRateLimited)
		local = &localLimiter{spec: e.RateLimit}
	}

	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if dep != nil {
			if err := dep.apply(core, w); err != nil {
				WriteError(w, req, err)
				return
			}
		}
		if g := core.loadGuard(); g != nil {
			var err error
			if req, err = g.Authorize(req, access); err != nil {
				WriteError(w, req, err)
				return
			}
		} else if access.Auth != nil {
			// Fail closed: a declared requirement must never be silently skipped.
			WriteError(w, req, errAuthNotConfigured)
			return
		} else if local != nil {
			// No security module: the declared limit still holds, by connection address.
			if ok, wait := local.allow(req); !ok {
				WriteError(w, req, RateLimitedError(wait))
				return
			}
		}
		if maxBody > 0 {
			limitBody(w, req, maxBody)
		}
		if plan.stream {
			prepareStream(core, w, req)
		}
		if plan.form != nil {
			// A multipart body spills to temporary files: remove them when the request ends.
			defer func() {
				if req.MultipartForm != nil {
					_ = req.MultipartForm.RemoveAll()
				}
			}()
		}
		var in Req
		if noInput {
			// nothing to bind or validate
		} else if hasCodec {
			// Generated code: plain Go, no reflection (see `graft generate`).
			if err := codec.Bind(req, &in, strict); err != nil {
				WriteError(w, req, err)
				return
			}
			if bad := codec.Validate(&in); len(bad) > 0 {
				WriteError(w, req, errs.Unprocessable("VALIDATION_FAILED", "request validation failed").With("violations", bad))
				return
			}
		} else {
			rv := reflect.ValueOf(&in)
			if err := plan.bind(req, rv); err != nil {
				WriteError(w, req, err)
				return
			}
			if bad := plan.validator.validate(rv.Elem()); len(bad) > 0 {
				WriteError(w, req, errs.Unprocessable("VALIDATION_FAILED", "request validation failed").With("violations", bad))
				return
			}
		}
		if selfValidates {
			if err := any(&in).(interface{ Validate() error }).Validate(); err != nil {
				if ee := errs.From(err); ee.Code != "INTERNAL" {
					WriteError(w, req, ee)
				} else {
					WriteError(w, req, errs.Unprocessable("VALIDATION_FAILED", err.Error()))
				}
				return
			}
		}
		ctx := req.Context()
		if im := req.Header.Get("If-Match"); im != "" {
			ctx = context.WithValue(ctx, ifMatchKey{}, im) // read by IfMatch; nothing is added when absent
		} else if requireIfMatch {
			WriteError(w, req, ErrPreconditionRequired)
			return
		}
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		var out Res
		var err error
		if rc != nil && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
			var hit bool
			out, hit, err = rc.get(ctx, req, func() (Res, error) { return run(ctx, in) })
			if hit {
				w.Header().Set("X-Cache", "HIT")
			} else {
				w.Header().Set("X-Cache", "MISS")
			}
		} else {
			out, err = run(ctx, in)
		}
		if err != nil {
			WriteError(w, req, err)
			return
		}
		if etagOf != nil || autoTag {
			var tag string
			readOnly := req.Method == http.MethodGet || req.Method == http.MethodHead
			if etagOf != nil {
				tag = quoteETag(etagOf(out))
			} else if readOnly && !noBody {
				if tag, err = autoETag(out); err != nil {
					WriteError(w, req, errs.Internal(err))
					return
				}
			}
			if tag != "" && tag != `""` {
				w.Header().Set("ETag", tag)
				if readOnly && etagMatches(req.Header.Get("If-None-Match"), tag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
		if resp, ok := any(out).(Responder); ok {
			if err := resp.Respond(w, req); err != nil {
				if started, _ := responseStarted(w); started {
					// The status and part of the body are on the wire: no envelope
					// can follow. Abort, so the client sees a broken transfer rather
					// than a complete-looking one.
					panic(http.ErrAbortHandler)
				}
				WriteError(w, req, err)
			}
			return
		}
		if noBody {
			core.writeBody(w, req, status, "", nil)
			return
		}
		core.writeBody(w, req, status, "", out)
	})
	for i := len(e.Middleware) - 1; i >= 0; i-- {
		handler = e.Middleware[i](handler)
	}
	route := &Route{
		Name: e.Name, Summary: e.Summary, Description: e.Description, Tags: e.Tags,
		Status: status, Req: reqT, Res: resT, Returns: e.Responses, Fails: e.Fails, Auth: e.Auth,
		Deprecated: e.Deprecated, Since: e.Since, Version: r.defaults.version, Timeout: e.Timeout, Idempotent: e.Idempotent, RateLimit: e.RateLimit, Cache: e.Cache, Public: e.Public, Tenant: e.Tenant, Internal: e.Hidden, Generated: hasCodec || noInput, plan: plan, docs: docs,
	}
	if annotate != nil {
		annotate(route)
	}
	r.handle(method+" "+path, handler, route)
}

var errAuthNotConfigured = errs.Unavailable("AUTH_NOT_CONFIGURED", "this endpoint requires authentication but no security module is installed")

func deref(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// jsonWriter is a pooled buffer with its encoder, so a response costs neither a
// new buffer nor a new json.Encoder.
type jsonWriter struct {
	buf bytes.Buffer
	enc *json.Encoder
}

var jsonPool = sync.Pool{New: func() any {
	jw := new(jsonWriter)
	jw.enc = json.NewEncoder(&jw.buf)
	jw.enc.SetEscapeHTML(false)
	return jw
}}

// contentLengthFrom is the body size from which the envelope writer sets
// Content-Length itself. Below it net/http computes the header when the handler
// returns, which costs nothing here; above it net/http would switch to chunked
// encoding, and a known length is better for clients and proxies.
const contentLengthFrom = 1024

// writeJSON writes v as the data of a success envelope.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, msg string, v any) {
	writeEnvelope(w, r, status, StatusSuccess, CodeOK, msg, v)
}

var jsonContentType = []string{"application/json"}[:1:1]
