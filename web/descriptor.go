package web

import (
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
)

// SchemaVersion identifies the Graft API Descriptor format.
const SchemaVersion = "graft.api/v1"

// Descriptor is the Graft API Descriptor (GAD): a complete, typed description
// of an application's HTTP API, derived from the same declarations that drive
// binding and validation, so it cannot drift from the code.
type Descriptor struct {
	Schema    string              `json:"schema"`
	App       AppDoc              `json:"app"`
	Endpoints []EndpointDoc       `json:"endpoints"`
	Types     map[string]*TypeDoc `json:"types"`
	Errors    []ErrorDoc          `json:"errors"`
	// Servers are base URLs for the API (server.docs.servers); empty means the host serving the docs.
	Servers []string `json:"servers,omitempty"`
	// Tags describes the endpoint tags (DocsMeta.Tags, server.docs.tags).
	Tags []TagDoc `json:"tags,omitempty"`
	// RPC lists the gRPC methods (the rpc module).
	//
	// Experimental: the cross-protocol descriptor may change in a minor release.
	RPC []RPCDoc `json:"rpc,omitempty"`
	// Topics lists the message topics published or consumed (the messaging module).
	//
	// Experimental: the cross-protocol descriptor may change in a minor release.
	Topics []TopicDoc `json:"topics,omitempty"`
	// Jobs lists the background jobs and their schedules (the jobs module).
	//
	// Experimental: the cross-protocol descriptor may change in a minor release.
	Jobs []JobDoc `json:"jobs,omitempty"`
	// Events lists the in-process events with subscribers (the events module).
	//
	// Experimental: the cross-protocol descriptor may change in a minor release.
	Events []EventDoc `json:"events,omitempty"`
}

// TagDoc describes an endpoint tag.
type TagDoc struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// AppDoc identifies the application in the API descriptor.
type AppDoc struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Profile string `json:"profile,omitempty"`
	// Title and Description come from server.docs.title / description or DocsMeta.
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// EndpointDoc is one operation.
type EndpointDoc struct {
	Name        string        `json:"name,omitempty"`
	Method      string        `json:"method"`
	Path        string        `json:"path"`
	Summary     string        `json:"summary,omitempty"`
	Description string        `json:"description,omitempty"`
	Tags        []string      `json:"tags,omitempty"`
	Since       string        `json:"since,omitempty"`
	Version     string        `json:"version,omitempty"` // set for endpoints registered through Router.Version
	Deprecated  *Deprecation  `json:"deprecated,omitempty"`
	Auth        *AuthSpec     `json:"auth,omitempty"`
	Public      bool          `json:"public,omitempty"`    // explicitly open to anonymous callers
	Tenant      string        `json:"tenant,omitempty"`    // required | optional | none; empty = the application default
	Generated   bool          `json:"generated,omitempty"` // binding and validation run as generated code, not reflection
	Behaviour   *BehaviourDoc `json:"behaviour,omitempty"`
	RequestType string        `json:"request_type,omitempty"`
	Params      []FieldDoc    `json:"params,omitempty"`
	Body        *BodyDoc      `json:"body,omitempty"`
	Responses   []ResponseDoc `json:"responses"`
	Errors      []string      `json:"errors,omitempty"` // codes, see Descriptor.Errors
	Stream      *StreamDoc    `json:"stream,omitempty"` // set for Server-Sent Events and WebSocket endpoints
}

// StreamDoc describes a long-lived endpoint. For "sse", Event is the type of each
// event. For "websocket", Send is what the server sends and Receive what the
// client sends.
type StreamDoc struct {
	Kind    string `json:"kind"` // sse | websocket
	Event   string `json:"event,omitempty"`
	Send    string `json:"send,omitempty"`
	Receive string `json:"receive,omitempty"`
}

// BehaviourDoc records an endpoint's timeout and idempotency.
type BehaviourDoc struct {
	Timeout    string `json:"timeout,omitempty"`
	Idempotent bool   `json:"idempotent,omitempty"`
	BodyLimit  int64  `json:"body_limit,omitempty"`
	// RateLimit describes Endpoint.RateLimit, e.g. "5 per minute, burst 5, per caller".
	RateLimit string `json:"rate_limit,omitempty"`
	// Cache describes Endpoint.Cache, e.g. "5m0s, shared".
	//
	// Experimental: response caching may change in a minor release.
	Cache string `json:"cache,omitempty"`
}

// BodyDoc describes an endpoint's request body.
type BodyDoc struct {
	ContentType string `json:"content_type"`
	// Formats are the other media types the body is accepted in
	// (Router.RegisterDecoder), with the same fields.
	//
	// Experimental: request decoders may change in a minor release.
	Formats []string   `json:"formats,omitempty"`
	Type    string     `json:"type"`
	Fields  []FieldDoc `json:"fields,omitempty"`
}

// ResponseDoc describes one response of an endpoint.
type ResponseDoc struct {
	Status      int    `json:"status"`
	Type        string `json:"type,omitempty"` // empty = no body
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind"`                   // success | extra
	ContentType string `json:"content_type,omitempty"` // set when it is not the default JSON, e.g. text/event-stream
	// Formats are the other media types the envelope is offered in
	// (Router.RegisterEncoder), chosen by the Accept header.
	//
	// Experimental: request decoders may change in a minor release.
	Formats []string `json:"formats,omitempty"`
}

// FieldDoc describes a parameter or a body/object field.
type FieldDoc struct {
	Name     string   `json:"name"`
	In       string   `json:"in,omitempty"` // path | query | header | cookie | body
	Type     string   `json:"type"`
	Nullable bool     `json:"nullable,omitempty"`
	Required bool     `json:"required,omitempty"`
	Default  string   `json:"default,omitempty"`
	Example  string   `json:"example,omitempty"`
	Doc      string   `json:"doc,omitempty"`
	Enum     []string `json:"enum,omitempty"`
	Rules    []string `json:"rules,omitempty"`
}

// TypeDoc is a named struct type.
type TypeDoc struct {
	Name   string     `json:"name"`
	Go     string     `json:"go"`
	Doc    string     `json:"doc,omitempty"`
	Fields []FieldDoc `json:"fields"`
}

// ErrorDoc is an entry of the error catalog.
type ErrorDoc struct {
	Code      string   `json:"code"`
	Status    int      `json:"status"`
	Message   string   `json:"message,omitempty"`
	Retryable bool     `json:"retryable,omitempty"`
	Standard  bool     `json:"standard,omitempty"` // produced by the framework itself
	Endpoints []string `json:"endpoints,omitempty"`
}

var (
	docsMu   sync.RWMutex
	docsText = map[string]string{}
)

// RegisterDocs supplies documentation text keyed "<import path>.Type" or
// "<import path>.Type.Field", normally from code generated out of Go doc comments
// (`graft generate`). A typed Doc() declaration always wins.
//
// Internal: support for code generated by graft generate; not part of the stable API. Regenerate after upgrading.
func RegisterDocs(text map[string]string) {
	docsMu.Lock()
	defer docsMu.Unlock()
	for k, v := range text {
		docsText[k] = v
	}
}

func lookupDoc(key string) string {
	docsMu.RLock()
	defer docsMu.RUnlock()
	return docsText[key]
}

// Standard errors the framework itself can produce.
var standardErrors = map[string]ErrorDoc{
	"INVALID_PARAMETER":      {Code: "INVALID_PARAMETER", Status: 400, Message: "invalid request parameters", Standard: true},
	"MALFORMED_JSON":         {Code: "MALFORMED_JSON", Status: 400, Message: "request body is not valid JSON", Standard: true},
	"INVALID_BODY":           {Code: "INVALID_BODY", Status: 400, Message: "request body has the wrong shape", Standard: true},
	"UNSUPPORTED_MEDIA_TYPE": {Code: "UNSUPPORTED_MEDIA_TYPE", Status: 415, Message: "Content-Type must be application/json", Standard: true},
	"PAYLOAD_TOO_LARGE":      {Code: "PAYLOAD_TOO_LARGE", Status: 413, Message: "request body too large", Standard: true},
	"VALIDATION_FAILED":      {Code: "VALIDATION_FAILED", Status: 422, Message: "request validation failed", Standard: true},
	"TIMEOUT":                {Code: "TIMEOUT", Status: 504, Message: "request timed out", Retryable: true, Standard: true},
	"INTERNAL":               {Code: "INTERNAL", Status: 500, Message: "internal error", Standard: true},
}

// tenantErrors are what the tenancy module can answer with. They are listed on
// the endpoints that declare a tenant mode, not globally: an endpoint that does not
// care about tenants cannot produce them.
var tenantErrors = map[string]ErrorDoc{
	"TENANT_REQUIRED":      {Code: "TENANT_REQUIRED", Status: 400, Message: "this endpoint needs a tenant: none was given"},
	"INVALID_TENANT":       {Code: "INVALID_TENANT", Status: 400, Message: "the tenant id is not valid"},
	"TENANT_MISMATCH":      {Code: "TENANT_MISMATCH", Status: 403, Message: "your credentials belong to a different tenant"},
	"TENANT_NOT_PERMITTED": {Code: "TENANT_NOT_PERMITTED", Status: 403, Message: "you are not allowed to act in this tenant"},
	"TENANT_NOT_FOUND":     {Code: "TENANT_NOT_FOUND", Status: 404, Message: "no such tenant"},
	"TENANT_SUSPENDED":     {Code: "TENANT_SUSPENDED", Status: 403, Message: "this tenant is not active"},
}

// Describe builds the API descriptor from the registered routes.
func (r *Router) Describe(app AppDoc, cfg Config) *Descriptor {
	d, _ := r.describe(app, cfg)
	return d
}

func (r *Router) describe(app AppDoc, cfg Config) (*Descriptor, *descBuilder) {
	b := &descBuilder{
		types:    map[string]*TypeDoc{},
		byType:   map[reflect.Type]string{},
		errors:   map[string]*ErrorDoc{},
		bodyCap:  cfg.MaxBodyBytes,
		goNameOf: map[string]reflect.Type{},
	}
	b.ext = r.core.ext.Load()
	d := &Descriptor{Schema: SchemaVersion, App: app, Types: b.types, Endpoints: []EndpointDoc{}}
	for _, rt := range r.Routes() {
		if rt.Internal {
			continue
		}
		d.Endpoints = append(d.Endpoints, b.endpoint(rt))
	}
	for _, e := range b.errors {
		sort.Strings(e.Endpoints)
		d.Errors = append(d.Errors, *e)
	}
	sort.Slice(d.Errors, func(i, j int) bool { return d.Errors[i].Code < d.Errors[j].Code })
	return d, b
}

// errorCatalog orders the error catalogue, with each error's endpoints.
func (b *descBuilder) errorCatalog() []ErrorDoc {
	var out []ErrorDoc
	for _, e := range b.errors {
		sort.Strings(e.Endpoints)
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

type descBuilder struct {
	ext      *extensions // the router's registered formats
	types    map[string]*TypeDoc
	byType   map[reflect.Type]string
	goNameOf map[string]reflect.Type
	errors   map[string]*ErrorDoc
	bodyCap  int64
}

func endpointID(rt Route) string {
	if rt.Name != "" {
		return rt.Name
	}
	return strings.TrimSpace(rt.Method + " " + rt.Pattern)
}

func (b *descBuilder) endpoint(rt Route) EndpointDoc {
	ed := EndpointDoc{
		Name: rt.Name, Method: rt.Method, Path: rt.Pattern, Summary: rt.Summary, Description: rt.Description,
		Tags: rt.Tags, Since: rt.Since, Version: rt.Version, Deprecated: rt.Deprecated, Auth: rt.Auth, Public: rt.Public, Generated: rt.Generated, Responses: []ResponseDoc{},
	}
	if rt.Timeout > 0 || rt.Idempotent || rt.RateLimit != nil || rt.Cache != nil {
		ed.Behaviour = &BehaviourDoc{Idempotent: rt.Idempotent}
		if rt.Timeout > 0 {
			ed.Behaviour.Timeout = rt.Timeout.String()
		}
		if rt.RateLimit != nil {
			ed.Behaviour.RateLimit = rt.RateLimit.String()
		}
		if rt.Cache != nil {
			ed.Behaviour.Cache = rt.Cache.String()
		}
	}
	if rt.Tenant != TenantDefault {
		ed.Tenant = rt.Tenant.String()
	}
	id := endpointID(rt)
	codes := map[string]bool{"INTERNAL": true}
	if rt.Tenant == TenantRequired || rt.Tenant == TenantOptional {
		for code, te := range tenantErrors {
			if code == "TENANT_REQUIRED" && rt.Tenant != TenantRequired {
				continue
			}
			te := te
			b.declare(&errorsFor{code: te.Code, status: te.Status, msg: te.Message}, id)
			codes[code] = true
		}
	}
	if rt.Req != emptyType {
		ed.RequestType = typeLabel(rt.Req)
	}
	if p := rt.plan; p != nil {
		for _, pp := range p.params {
			ed.Params = append(ed.Params, b.paramDoc(pp))
			codes["INVALID_PARAMETER"] = true
		}
		if p.bodyField >= 0 {
			ct := "application/json"
			if p.form != nil || p.stream {
				ct = "multipart/form-data" // a Form accepts application/x-www-form-urlencoded too
			}
			body := &BodyDoc{ContentType: ct}
			if p.form == nil && !p.stream {
				body.Formats = b.ext.acceptedBodyTypes(p.bodyType)[1:]
			}
			if !p.stream { // a stream's parts are read one by one: there is no schema
				body.Type = b.typeRef(p.bodyType)
			}
			if t := deref(p.bodyType); !p.stream && t.Kind() == reflect.Struct && t != timeType {
				body.Fields = b.structFields(t)
			}
			ed.Body = body
			codes["MALFORMED_JSON"], codes["INVALID_BODY"] = true, true
			codes["UNSUPPORTED_MEDIA_TYPE"], codes["PAYLOAD_TOO_LARGE"] = true, true
		}
		if p.validator.root != nil {
			codes["VALIDATION_FAILED"] = true
		}
	}
	if rt.Timeout > 0 {
		codes["TIMEOUT"] = true
	}
	if rt.Auth != nil {
		codes["UNAUTHENTICATED"], codes["FORBIDDEN"] = true, true
		b.declare(&errorsFor{code: "UNAUTHENTICATED", status: 401, msg: "authentication required", standard: true}, id)
		b.declare(&errorsFor{code: "FORBIDDEN", status: 403, msg: "insufficient permissions", standard: true}, id)
	}
	success := ResponseDoc{Status: rt.Status, Kind: "success"}
	if rt.Res != emptyType {
		success.Type = b.typeRef(rt.Res)
	}
	if b.ext != nil && !rt.Res.Implements(reflect.TypeFor[Responder]()) {
		for _, e := range b.ext.encoders {
			if handles(e.enc, rt.Res) {
				success.Formats = append(success.Formats, e.mediaType)
			}
		}
	}
	var describedExtra []ResponseInfo
	if len(rt.docs) > 0 {
		d := rt.docs[0]
		success.Status, success.ContentType, success.Description = rt.Status, d.ContentType, d.Description
		success.Type = ""
		if d.Type != nil {
			success.Type = b.typeRef(d.Type)
		}
		describedExtra = rt.docs[1:]
	}
	if st := rt.Stream; st != nil {
		switch st.Kind {
		case "sse":
			success.ContentType, success.Type = "text/event-stream", b.typeRef(st.Event)
			ed.Stream = &StreamDoc{Kind: "sse", Event: success.Type}
			success.Description = "a stream of server-sent events"
		case "websocket":
			ed.Stream = &StreamDoc{Kind: "websocket", Send: b.typeRef(st.Event), Receive: b.typeRef(st.Receive)}
			success.Description = "switches to the WebSocket protocol"
		}
	}
	ed.Responses = append(ed.Responses, success)
	for _, d := range describedExtra {
		rd := ResponseDoc{Status: d.Status, ContentType: d.ContentType, Description: d.Description, Kind: "extra"}
		if d.Type != nil {
			rd.Type = b.typeRef(d.Type)
		}
		ed.Responses = append(ed.Responses, rd)
	}
	for _, ret := range rt.Returns {
		ed.Responses = append(ed.Responses, ResponseDoc{Status: ret.Status, Type: b.typeRef(ret.Type), Description: ret.Description, Kind: "extra"})
	}
	for _, f := range rt.Fails {
		b.declare(&errorsFor{code: f.Code, status: f.HTTPStatus, msg: f.Message, retry: f.Retryable}, id)
		codes[f.Code] = true
	}
	for c := range codes {
		if std, ok := standardErrors[c]; ok {
			b.declare(&errorsFor{code: std.Code, status: std.Status, msg: std.Message, retry: std.Retryable, standard: true}, id)
		}
		ed.Errors = append(ed.Errors, c)
	}
	sort.Strings(ed.Errors)
	return ed
}

func (b *descBuilder) paramDoc(pp paramPlan) FieldDoc {
	fd := FieldDoc{Name: pp.name, In: pp.kind.String(), Type: b.typeRef(pp.valueType), Required: pp.required,
		Nullable: pp.valueType.Kind() == reflect.Pointer}
	if pp.hasDef {
		fd.Default = formatValue(pp.def.Interface())
	}
	applyNote(&fd, pp.note)
	return fd
}

// applyNote copies the typed declaration (doc, example, enum, rules) onto a field doc.
func applyNote(fd *FieldDoc, n *spec) {
	if n == nil {
		return
	}
	fd.Doc, fd.Example = n.doc, n.example
	fd.Required = fd.Required || n.required
	fd.Enum = n.enum
	for _, r := range n.rules {
		fd.Rules = append(fd.Rules, r.String())
	}
}

type errorsFor struct {
	code     string
	status   int
	msg      string
	retry    bool
	standard bool
}

func (b *descBuilder) declare(e *errorsFor, endpoint string) {
	cur := b.errors[e.code]
	if cur == nil {
		cur = &ErrorDoc{Code: e.code, Status: e.status, Message: e.msg, Retryable: e.retry, Standard: e.standard}
		b.errors[e.code] = cur
	}
	for _, ep := range cur.Endpoints {
		if ep == endpoint {
			return
		}
	}
	cur.Endpoints = append(cur.Endpoints, endpoint)
}

// typeLabel is the Go-facing name of a type, without registration.
func typeLabel(t reflect.Type) string {
	if t.Name() != "" {
		return t.Name()
	}
	return t.String()
}

// typeRef returns the descriptor type expression for t, registering named
// struct types: "string", "int", "[]User", "map[string]User", "time", ...
func (b *descBuilder) typeRef(t reflect.Type) string {
	switch {
	case t == timeType:
		return "time"
	case t == durationType:
		return "duration"
	case t == reflect.TypeFor[http.Header]():
		return "map[string][]string"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return b.typeRef(t.Elem())
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "bool"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return t.Kind().String()
	case reflect.Float32, reflect.Float64:
		return t.Kind().String()
	case reflect.Interface:
		return "any"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "bytes"
		}
		return "[]" + b.typeRef(t.Elem())
	case reflect.Map:
		return "map[" + b.typeRef(t.Key()) + "]" + b.typeRef(t.Elem())
	case reflect.Struct:
		return b.structRef(t)
	}
	return t.String()
}

func (b *descBuilder) structRef(t reflect.Type) string {
	if name, ok := b.byType[t]; ok {
		return name
	}
	name := t.Name()
	if name == "" {
		name = "object"
		return name
	}
	name = sanitize(name)
	if other, taken := b.goNameOf[name]; taken && other != t {
		name = sanitize(lastSegment(t.PkgPath())) + "." + name
	}
	b.byType[t], b.goNameOf[name] = name, t
	td := &TypeDoc{Name: name, Go: t.PkgPath() + "." + t.Name(), Doc: lookupDoc(t.PkgPath() + "." + t.Name())}
	b.types[name] = td // register before walking: handles recursive types
	td.Fields = b.structFields(t)
	return name
}

func lastSegment(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// sanitize turns generic instantiations like Page[a/b.User] into Page[User].
func sanitize(n string) string {
	for {
		i := strings.IndexByte(n, '[')
		if i < 0 {
			return n
		}
		j := strings.LastIndexByte(n, ']')
		inner := n[i+1 : j]
		parts := strings.Split(inner, ",")
		for k, p := range parts {
			parts[k] = lastSegment(strings.TrimSpace(p))
			if d := strings.LastIndexByte(parts[k], '.'); d >= 0 {
				parts[k] = parts[k][d+1:]
			}
		}
		return n[:i] + "<" + strings.Join(parts, ",") + ">" + n[j+1:]
	}
}

// structFields lists a struct type's documented fields: names and shapes from
// the type, constraints and docs from its Fields() declarations.
func (b *descBuilder) structFields(t reflect.Type) []FieldDoc {
	var out []FieldDoc
	notes, _ := cachedDecls(t) // errors already surfaced at registration
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous && f.Type.Kind() == reflect.Struct && f.Tag.Get("json") == "" {
			out = append(out, b.structFields(f.Type)...) // embedded: flattened, as encoding/json does
			continue
		}
		if strings.Split(f.Tag.Get("json"), ",")[0] == "-" {
			continue
		}
		fd := FieldDoc{Name: jsonName(f), Type: b.typeRef(f.Type), Nullable: f.Type.Kind() == reflect.Pointer}
		applyNote(&fd, notes[i])
		if fd.Doc == "" {
			fd.Doc = lookupDoc(t.PkgPath() + "." + t.Name() + "." + f.Name)
		}
		out = append(out, fd)
	}
	return out
}
