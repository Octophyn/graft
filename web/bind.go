package web

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Octophyn/graft/errs"
)

// Violation describes one invalid input field.
type Violation struct {
	Field   string `json:"field"`
	In      string `json:"in"` // path | query | header | cookie | body
	Rule    string `json:"rule,omitempty"`
	Message string `json:"message"`
}

type paramPlan struct {
	field     int
	kind      inputKind
	name      string // header names are canonicalised
	valueType reflect.Type
	hasFlag   bool // wrapper has a Set field
	def       reflect.Value
	hasDef    bool
	required  bool
	note      *spec
	set       func(dst reflect.Value, vals []string) error
}

// inputPlan is compiled once per endpoint from the request type. Nothing is
// parsed per request. A generated binder can replace it later without
// changing the public API.
type inputPlan struct {
	reqType   reflect.Type
	params    []paramPlan
	bodyField int // -1 when the request has no body
	bodyType  reflect.Type
	form      *formPlan // set when the body is a web.Form
	stream    bool      // the body is a streamed web.Multipart
	strict    bool
	usesQuery bool
	validator *validator
}

var (
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
	durationType        = reflect.TypeFor[time.Duration]()
)

// Empty is the request or response type for endpoints with no input/output.
type Empty struct{}

var emptyType = reflect.TypeFor[Empty]()

func compileInput(t reflect.Type, path string, strict bool) (*inputPlan, error) {
	p := &inputPlan{reqType: t, bodyField: -1, strict: strict}
	if t == emptyType {
		p.validator = &validator{}
		return p, nil
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("request type %s must be a struct of web.Path/Query/Header/Cookie/Body fields (or web.Empty)", t)
	}
	notes, err := declsOf(t)
	if err != nil {
		return nil, err
	}
	wild := wildcards(path)
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			return nil, fmt.Errorf("%s.%s: request types may only contain exported typed fields", t, f.Name)
		}
		if !f.Type.Implements(inputWrapperType) {
			return nil, fmt.Errorf("%s.%s has type %s: request fields must be web.Path, web.Query, web.Header, web.Cookie or web.Body", t, f.Name, f.Type)
		}
		kind := reflect.Zero(f.Type).Interface().(inputWrapper).graftInput()
		if kind == inStream {
			if p.bodyField >= 0 {
				return nil, fmt.Errorf("%s has more than one body field (a request has one body: web.Body, web.Form or web.Multipart)", t)
			}
			if notes[i] != nil {
				return nil, fmt.Errorf("%s.%s: a streamed web.Multipart body has no declared rules; check parts as you read them", t, f.Name)
			}
			p.bodyField, p.bodyType, p.stream = i, f.Type, true
			continue
		}
		valueType := f.Type.Field(0).Type
		if kind == inBody || kind == inForm {
			if p.bodyField >= 0 {
				return nil, fmt.Errorf("%s has more than one body field (a request has one body: web.Body, web.Form or web.Multipart)", t)
			}
			if kind == inForm {
				fp, err := compileForm(valueType)
				if err != nil {
					return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
				}
				p.form = fp
			}
			if n := notes[i]; n != nil {
				return nil, fmt.Errorf("%s.%s: declare body rules on the body type's Fields(), not on the Body field", t, f.Name)
			}
			p.bodyField, p.bodyType = i, valueType
			continue
		}
		pp := paramPlan{field: i, kind: kind, valueType: valueType, hasFlag: f.Type.NumField() > 1, note: notes[i], required: kind == inPath}
		pp.name = wireName(kind, f.Name)
		if n := pp.note; n != nil {
			if n.kind != kind {
				return nil, fmt.Errorf("%s.%s is a %s parameter but is declared with the %s declaration", t, f.Name, kind, n.kind)
			}
			if n.name != "" {
				pp.name = n.name
			}
			pp.required = pp.required || n.required
			if n.hasDef {
				pp.def, pp.hasDef = reflect.ValueOf(n.def), true
			}
		}
		set, err := makeSetter(valueType)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
		}
		pp.set = set
		switch kind {
		case inPath:
			if !wild[pp.name] {
				return nil, fmt.Errorf("%s.%s: path parameter {%s} is not in pattern %q", t, f.Name, pp.name, path)
			}
		case inQuery:
			p.usesQuery = true
		case inHeader:
			pp.name = http.CanonicalHeaderKey(pp.name)
		}
		p.params = append(p.params, pp)
	}
	for name := range wild {
		found := false
		for _, pp := range p.params {
			found = found || (pp.kind == inPath && pp.name == name)
		}
		if !found {
			return nil, fmt.Errorf("pattern %q has {%s} but %s has no web.Path field named for it (field %s)", path, name, t, exportName(name))
		}
	}
	v, err := compileRequestValidator(p, notes)
	if err != nil {
		return nil, err
	}
	p.validator = v
	return p, nil
}

// exportName turns user_id into UserID-ish for error hints.
func exportName(wire string) string {
	var b strings.Builder
	for _, part := range strings.Split(wire, "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

// wildcards returns the {name} segments of a pattern.
func wildcards(pattern string) map[string]bool {
	out := map[string]bool{}
	for {
		i := strings.IndexByte(pattern, '{')
		if i < 0 {
			return out
		}
		j := strings.IndexByte(pattern[i:], '}')
		if j < 0 {
			return out
		}
		name := strings.TrimSuffix(pattern[i+1:i+j], "...")
		if name != "$" {
			out[name] = true
		}
		pattern = pattern[i+j+1:]
	}
}

// bind fills dst (a pointer to the request struct) from r.
func (p *inputPlan) bind(r *http.Request, dst reflect.Value) error {
	v := dst.Elem()
	if p.stream {
		m, err := bindStream(r)
		if err != nil {
			return err
		}
		v.Field(p.bodyField).Set(reflect.ValueOf(m))
	} else if p.bodyField >= 0 {
		body := v.Field(p.bodyField).Field(0)
		if p.form != nil {
			if err := p.form.decode(r, body); err != nil {
				return err
			}
		} else if err := decodeBody(r, body.Addr().Interface(), p.strict); err != nil {
			return err
		}
	}
	var q url.Values
	if p.usesQuery {
		q = r.URL.Query()
	}
	var bad []Violation
	for i := range p.params {
		pp := &p.params[i]
		var vals []string
		switch pp.kind {
		case inPath:
			if s := r.PathValue(pp.name); s != "" {
				vals = []string{s}
			}
		case inQuery:
			vals = q[pp.name]
		case inHeader:
			vals = r.Header[pp.name]
		case inCookie:
			if c, err := r.Cookie(pp.name); err == nil {
				vals = []string{c.Value}
			}
		}
		fv := v.Field(pp.field)
		sent := len(vals) > 0 && !(len(vals) == 1 && vals[0] == "" && pp.kind == inQuery)
		if !sent {
			switch {
			case pp.hasDef:
				fv.Field(0).Set(pp.def)
			case pp.required:
				bad = append(bad, Violation{Field: pp.name, In: pp.kind.String(), Rule: "required", Message: "is required"})
			}
			continue
		}
		if err := pp.set(fv.Field(0), vals); err != nil {
			bad = append(bad, Violation{Field: pp.name, In: pp.kind.String(), Rule: "type", Message: err.Error()})
			continue
		}
		if pp.hasFlag {
			fv.Field(1).SetBool(true)
		}
	}
	if len(bad) > 0 {
		return errs.BadRequest("INVALID_PARAMETER", "invalid request parameters").With("violations", bad)
	}
	return nil
}

func decodeBody(r *http.Request, dst any, strict bool) error {
	if r.Body == nil || r.Body == http.NoBody {
		return nil // required body fields are reported by validation
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || (mt != "application/json" && !strings.HasSuffix(mt, "+json")) {
			if err == nil {
				if derr, ok := decodeOther(r, mt, dst, strict); ok {
					return derr
				}
			}
			if x := extOf(r); x != nil && len(x.decoders) > 0 {
				accepted := x.acceptedBodyTypes(reflect.TypeOf(dst).Elem())
				return errs.New("UNSUPPORTED_MEDIA_TYPE", "Content-Type must be one of "+strings.Join(accepted, ", "),
					http.StatusUnsupportedMediaType, 3).With("accepted", accepted)
			}
			return errs.New("UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json",
				http.StatusUnsupportedMediaType, 3)
		}
	}
	dec := json.NewDecoder(r.Body)
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // empty body: required fields are reported by validation
		}
		return jsonError(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				return err
			}
		}
		return errs.BadRequest("MALFORMED_JSON", "request body must contain a single JSON value")
	}
	return nil
}

func jsonError(err error) error {
	var (
		tooBig *http.MaxBytesError
		syn    *json.SyntaxError
		typ    *json.UnmarshalTypeError
	)
	switch {
	case errors.As(err, &tooBig):
		return err
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errs.BadRequest("MALFORMED_JSON", "request body is truncated JSON")
	case errors.As(err, &syn):
		return errs.BadRequest("MALFORMED_JSON", fmt.Sprintf("malformed JSON at byte %d", syn.Offset))
	case errors.As(err, &typ):
		return errs.BadRequest("INVALID_BODY", "invalid request body").With("violations", []Violation{
			{Field: typ.Field, In: "body", Rule: "type", Message: "expected " + typ.Type.String() + ", got JSON " + typ.Value}})
	default:
		return errs.BadRequest("INVALID_BODY", strings.TrimPrefix(err.Error(), "json: "))
	}
}

// makeSetter builds a parser for one parameter type. Slices accept repeated
// values or a comma-separated list; pointers make the parameter optional.
func makeSetter(t reflect.Type) (func(reflect.Value, []string) error, error) {
	switch {
	case t.Kind() == reflect.Pointer:
		inner, err := makeSetter(t.Elem())
		if err != nil {
			return nil, err
		}
		return func(dst reflect.Value, vals []string) error {
			n := reflect.New(t.Elem())
			if err := inner(n.Elem(), vals); err != nil {
				return err
			}
			dst.Set(n)
			return nil
		}, nil
	case t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8:
		one, err := makeScalar(t.Elem())
		if err != nil {
			return nil, err
		}
		return func(dst reflect.Value, vals []string) error {
			if len(vals) == 1 {
				vals = strings.Split(vals[0], ",")
			}
			s := reflect.MakeSlice(t, len(vals), len(vals))
			for i, v := range vals {
				if err := one(s.Index(i), strings.TrimSpace(v)); err != nil {
					return err
				}
			}
			dst.Set(s)
			return nil
		}, nil
	}
	one, err := makeScalar(t)
	if err != nil {
		return nil, err
	}
	return func(dst reflect.Value, vals []string) error { return one(dst, vals[0]) }, nil
}

func makeScalar(t reflect.Type) (func(reflect.Value, string) error, error) {
	if t == durationType {
		return func(dst reflect.Value, s string) error {
			d, err := time.ParseDuration(s)
			if err != nil {
				return fmt.Errorf("invalid duration %q", s)
			}
			dst.SetInt(int64(d))
			return nil
		}, nil
	}
	if reflect.PointerTo(t).Implements(textUnmarshalerType) {
		return func(dst reflect.Value, s string) error {
			if err := dst.Addr().Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s)); err != nil {
				return fmt.Errorf("invalid value %q", s)
			}
			return nil
		}, nil
	}
	switch t.Kind() {
	case reflect.String:
		return func(dst reflect.Value, s string) error { dst.SetString(s); return nil }, nil
	case reflect.Bool:
		return func(dst reflect.Value, s string) error {
			v, err := strconv.ParseBool(s)
			if err != nil {
				return fmt.Errorf("invalid boolean %q", s)
			}
			dst.SetBool(v)
			return nil
		}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return func(dst reflect.Value, s string) error {
			v, err := strconv.ParseInt(s, 10, t.Bits())
			if err != nil {
				return fmt.Errorf("invalid integer %q", s)
			}
			dst.SetInt(v)
			return nil
		}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return func(dst reflect.Value, s string) error {
			v, err := strconv.ParseUint(s, 10, t.Bits())
			if err != nil {
				return fmt.Errorf("invalid unsigned integer %q", s)
			}
			dst.SetUint(v)
			return nil
		}, nil
	case reflect.Float32, reflect.Float64:
		return func(dst reflect.Value, s string) error {
			v, err := strconv.ParseFloat(s, t.Bits())
			if err != nil {
				return fmt.Errorf("invalid number %q", s)
			}
			dst.SetFloat(v)
			return nil
		}, nil
	}
	return nil, fmt.Errorf("unsupported parameter type %s", t)
}
