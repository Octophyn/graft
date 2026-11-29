package web

import (
	"fmt"
	"reflect"
	"strings"
	"unicode"
)

// Request types are structs made only of these typed wrappers. Where a value
// comes from is its type, not a string tag:
//
//	type GetUserReq struct {
//	    ID    web.Path[int]
//	    Limit web.Query[int]
//	    Trace web.Header[string]
//	    Body  web.Body[CreateUser]   // at most one
//	}
//
// Read values as in.ID.Value. For Query, Header and Cookie, Set reports
// whether the client sent the value (a default does not set it).

// Path is a path parameter, always required. Its wire name is the field name
// in snake_case, e.g. UserID matches {user_id}.
type Path[T any] struct{ Value T }

// Query is a query-string parameter (snake_case field name).
type Query[T any] struct {
	Value T
	Set   bool
}

// Header is a request header (field name in Header-Case: TraceID -> Trace-Id).
type Header[T any] struct {
	Value T
	Set   bool
}

// Cookie is a request cookie (snake_case field name).
type Cookie[T any] struct {
	Value T
	Set   bool
}

// Body is the JSON request body.
type Body[T any] struct{ Value T }

type inputKind int

const (
	inPath inputKind = iota
	inQuery
	inHeader
	inCookie
	inBody
	inForm
	inStream
)

func (k inputKind) String() string {
	return [...]string{"path", "query", "header", "cookie", "body", "form", "body"}[k]
}

func (Path[T]) graftInput() inputKind   { return inPath }
func (Query[T]) graftInput() inputKind  { return inQuery }
func (Header[T]) graftInput() inputKind { return inHeader }
func (Cookie[T]) graftInput() inputKind { return inCookie }
func (Body[T]) graftInput() inputKind   { return inBody }

type inputWrapper interface{ graftInput() inputKind }

var inputWrapperType = reflect.TypeFor[inputWrapper]()

// Decl is a typed declaration about one field: docs, example, default and
// validation rules. Build them in a Fields() method (see Rules).
type Decl interface{ declSpec() *spec }

type ruleSpec struct {
	name string // min max minlen maxlen len email url uuid
	arg  any
}

func (r ruleSpec) String() string {
	if r.arg == nil {
		return r.name
	}
	return fmt.Sprintf("%s=%v", r.name, r.arg)
}

type spec struct {
	ptr       uintptr      // address of the declared field in the scratch value
	typ       reflect.Type // type of the declared field (wrapper type for params)
	valueType reflect.Type
	kind      inputKind
	name      string // wire-name override (params)
	doc       string
	example   string
	def       any
	hasDef    bool
	required  bool
	enum      []string
	rules     []ruleSpec
	problems  []string // misuse found while building; reported at registration
}

// Rules is the typed builder for one field's declaration. Obtain it from
// PathParam, QueryParam, HeaderParam, CookieParam or Field, inside a Fields()
// method on the type, using a pointer receiver:
//
//	func (r *ListReq) Fields() []web.Decl {
//	    return []web.Decl{
//	        web.QueryParam(&r.Limit).Default(20).Range(1, 100).Doc("Page size"),
//	        web.HeaderParam(&r.Trace).Name("X-Trace-Id"),
//	    }
//	}
//
// Declarations reference the real fields, so renames are refactor-safe and
// misuse (Min on a string, a field that does not exist) fails at startup.
type Rules[T any] struct{ s spec }

func (r *Rules[T]) declSpec() *spec { return &r.s }

func newRules[T any](p any, typ reflect.Type, kind inputKind) *Rules[T] {
	return &Rules[T]{s: spec{ptr: reflect.ValueOf(p).Pointer(), typ: typ, valueType: reflect.TypeFor[T](), kind: kind}}
}

// PathParam declares a Path field.
func PathParam[T any](p *Path[T]) *Rules[T] {
	return newRules[T](p, reflect.TypeFor[Path[T]](), inPath)
}

// QueryParam declares a Query field.
func QueryParam[T any](p *Query[T]) *Rules[T] {
	return newRules[T](p, reflect.TypeFor[Query[T]](), inQuery)
}

// HeaderParam declares a Header field.
func HeaderParam[T any](p *Header[T]) *Rules[T] {
	return newRules[T](p, reflect.TypeFor[Header[T]](), inHeader)
}

// CookieParam declares a Cookie field.
func CookieParam[T any](p *Cookie[T]) *Rules[T] {
	return newRules[T](p, reflect.TypeFor[Cookie[T]](), inCookie)
}

// Field declares a plain struct field (a body or response type's field).
func Field[T any](p *T) *Rules[T] { return newRules[T](p, reflect.TypeFor[T](), inBody) }

func (r *Rules[T]) problem(format string, a ...any) {
	r.s.problems = append(r.s.problems, fmt.Sprintf(format, a...))
}

// Doc sets the description shown in Graft Docs.
func (r *Rules[T]) Doc(text string) *Rules[T] { r.s.doc = text; return r }

// Example sets a sample value shown in Graft Docs and the try-it console.
func (r *Rules[T]) Example(v T) *Rules[T] { r.s.example = formatValue(v); return r }

// Default is applied when the client does not send the parameter. Only
// parameters have defaults; set body defaults in your handler.
func (r *Rules[T]) Default(v T) *Rules[T] {
	if r.s.kind == inBody {
		r.problem("Default is only valid for Path/Query/Header/Cookie parameters")
		return r
	}
	r.s.def, r.s.hasDef = v, true
	return r
}

// Required: a parameter must be sent; a body field must be non-zero (use a
// pointer type when zero is a legal value).
func (r *Rules[T]) Required() *Rules[T] { r.s.required = true; return r }

// Name overrides the wire name of a parameter (e.g. "X-Trace-Id").
func (r *Rules[T]) Name(wire string) *Rules[T] {
	if r.s.kind == inBody {
		r.problem("Name is only valid for parameters; body names come from the json tag")
		return r
	}
	r.s.name = wire
	return r
}

// Min and Max bound numbers and durations.
func (r *Rules[T]) Min(v T) *Rules[T] { r.s.rules = append(r.s.rules, ruleSpec{"min", v}); return r }

// Max requires the value to be at most v.
func (r *Rules[T]) Max(v T) *Rules[T] { r.s.rules = append(r.s.rules, ruleSpec{"max", v}); return r }

// Range is Min and Max together.
func (r *Rules[T]) Range(lo, hi T) *Rules[T] { return r.Min(lo).Max(hi) }

// MinLen, MaxLen and Len bound string (in characters), slice and map length.
func (r *Rules[T]) MinLen(n int) *Rules[T] {
	r.s.rules = append(r.s.rules, ruleSpec{"minlen", n})
	return r
}

// MaxLen requires a string or collection to have at most n elements.
func (r *Rules[T]) MaxLen(n int) *Rules[T] {
	r.s.rules = append(r.s.rules, ruleSpec{"maxlen", n})
	return r
}

// Len requires a string or collection to have exactly n elements.
func (r *Rules[T]) Len(n int) *Rules[T] { r.s.rules = append(r.s.rules, ruleSpec{"len", n}); return r }

// OneOf restricts the value to an enum (typed; constants work).
func (r *Rules[T]) OneOf(values ...T) *Rules[T] {
	for _, v := range values {
		r.s.enum = append(r.s.enum, formatValue(v))
	}
	return r
}

// Email, URL and UUID are string format checks.
func (r *Rules[T]) Email() *Rules[T] { r.s.rules = append(r.s.rules, ruleSpec{"email", nil}); return r }

// URL requires an absolute http(s) URL.
func (r *Rules[T]) URL() *Rules[T] { r.s.rules = append(r.s.rules, ruleSpec{"url", nil}); return r }

// UUID requires a UUID.
func (r *Rules[T]) UUID() *Rules[T] { r.s.rules = append(r.s.rules, ruleSpec{"uuid", nil}); return r }

func formatValue(v any) string {
	rv := reflect.ValueOf(v)
	for rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return ""
		}
		rv = rv.Elem()
	}
	if !rv.IsValid() {
		return ""
	}
	return fmt.Sprint(rv.Interface())
}

type declarer interface{ Fields() []Decl }

// declsOf returns the declarations of t's direct fields, keyed by field
// index. Cached by the caller via declCache.
func declsOf(t reflect.Type) (map[int]*spec, error) {
	if t.Kind() != reflect.Struct {
		return nil, nil
	}
	scratch := reflect.New(t)
	d, ok := scratch.Interface().(declarer)
	if !ok {
		return nil, nil
	}
	out := map[int]*spec{}
	for _, decl := range d.Fields() {
		s := decl.declSpec()
		if len(s.problems) > 0 {
			return nil, fmt.Errorf("%s.Fields(): %s", t, strings.Join(s.problems, "; "))
		}
		idx := -1
		for i := range t.NumField() {
			f := scratch.Elem().Field(i)
			if f.CanAddr() && f.Addr().Pointer() == s.ptr && f.Type() == s.typ {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("%s.Fields(): a declaration does not reference a direct field of %s (use a pointer receiver and &r.Field)", t, t)
		}
		if _, dup := out[idx]; dup {
			return nil, fmt.Errorf("%s.Fields(): field %s is declared twice", t, t.Field(idx).Name)
		}
		out[idx] = s
	}
	return out, nil
}

// wireName derives a parameter's wire name from its Go field name.
func wireName(kind inputKind, goName string) string {
	snake := snakeCase(goName)
	if kind != inHeader {
		return snake
	}
	parts := strings.Split(snake, "_")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, "-")
}

// snakeCase converts GracefulShutdown -> graceful_shutdown, TraceID -> trace_id.
func snakeCase(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if unicode.IsUpper(c) {
			if i > 0 && (unicode.IsLower(r[i-1]) || unicode.IsDigit(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
				b.WriteByte('_')
			}
			c = unicode.ToLower(c)
		}
		b.WriteRune(c)
	}
	return b.String()
}
