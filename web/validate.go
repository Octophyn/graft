package web

import (
	"fmt"
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The validator is compiled once per request type from typed declarations
// (Fields() methods). Semantics:
//
//	Required   non-zero (string non-empty, pointer non-nil, slice non-empty).
//	           For parameters it means "must be sent". Use a pointer type when
//	           zero is a legal value.
//	Min/Max    numbers and durations; MinLen/MaxLen/Len for strings (runes),
//	           slices and maps; OneOf for enums; Email/URL/UUID for strings.
//
// An empty optional string skips its rules, so Email on an optional field only
// fires when a value is given. Numbers are always checked (0 is a value).
// Nested structs, pointers to structs and slices of structs are validated
// automatically using each type's own Fields() declarations, with paths such
// as "items[2].qty".
type validator struct{ root vnode }

type vnode func(v reflect.Value, path, in string, out *[]Violation)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var timeType = reflect.TypeFor[time.Time]()

func (v *validator) validate(val reflect.Value) []Violation {
	if v.root == nil {
		return nil
	}
	var out []Violation
	v.root(val, "", "body", &out)
	return out
}

// compileRequestValidator validates parameter wrappers and the body value.
func compileRequestValidator(p *inputPlan, notes map[int]*spec) (*validator, error) {
	type item struct {
		field   int
		name    string
		in      string
		node    vnode
		flagged bool
		hasDef  bool
	}
	var items []item
	seen := map[reflect.Type]bool{}
	for _, pp := range p.params {
		node, err := compileValue(pp.valueType, pp.note, true, seen)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", p.reqType, p.reqType.Field(pp.field).Name, err)
		}
		if node != nil {
			items = append(items, item{pp.field, pp.name, pp.kind.String(), node, pp.hasFlag, pp.hasDef})
		}
	}
	if p.bodyField >= 0 && !p.stream {
		var node vnode
		var err error
		if p.form != nil {
			// A form names its fields as the client sends them (formFieldName),
			// so a rule failure points at the same name as a parse failure.
			node, err = compileStructNamed(p.bodyType, seen, func(f reflect.StructField) string {
				if n := formFieldName(f); n != "" {
					return n
				}
				return f.Name // json:"-": not bound, but its rules still run
			})
		} else {
			node, err = compileValue(p.bodyType, nil, false, seen)
		}
		if err != nil {
			return nil, err
		}
		if node != nil {
			items = append(items, item{field: p.bodyField, in: "body", node: node})
		}
	}
	if len(items) == 0 {
		return &validator{}, nil
	}
	return &validator{root: func(v reflect.Value, _, _ string, out *[]Violation) {
		for _, it := range items {
			fv := v.Field(it.field)
			if it.flagged && !it.hasDef && !fv.Field(1).Bool() {
				continue // optional parameter that was not sent
			}
			it.node(fv.Field(0), it.name, it.in, out)
		}
	}}, nil
}

// declCache memoises declsOf per type.
var declCache sync.Map

func cachedDecls(t reflect.Type) (map[int]*spec, error) {
	if c, ok := declCache.Load(t); ok {
		r := c.(declResult)
		return r.notes, r.err
	}
	n, err := declsOf(t)
	declCache.Store(t, declResult{n, err})
	return n, err
}

type declResult struct {
	notes map[int]*spec
	err   error
}

func compileStruct(t reflect.Type, seen map[reflect.Type]bool) (vnode, error) {
	return compileStructNamed(t, seen, jsonName)
}

// compileStructNamed is compileStruct with the violation names of t's own
// fields chosen by name (nested structs use jsonName).
func compileStructNamed(t reflect.Type, seen map[reflect.Type]bool, name func(reflect.StructField) string) (vnode, error) {
	if seen[t] {
		return nil, nil // recursive types are validated one level deep
	}
	seen[t] = true
	defer delete(seen, t)
	notes, err := cachedDecls(t)
	if err != nil {
		return nil, err
	}
	type fieldNode struct {
		idx  int
		name string
		node vnode
	}
	var fields []fieldNode
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		node, err := compileValue(f.Type, notes[i], false, seen)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t, f.Name, err)
		}
		if node != nil {
			fields = append(fields, fieldNode{i, name(f), node})
		}
	}
	if len(fields) == 0 {
		return nil, nil
	}
	return func(v reflect.Value, path, in string, out *[]Violation) {
		for _, f := range fields {
			p := f.name
			if path != "" {
				p = path + "." + f.name
			}
			f.node(v.Field(f.idx), p, in, out)
		}
	}, nil
}

func jsonName(f reflect.StructField) string {
	if j := strings.Split(f.Tag.Get("json"), ",")[0]; j != "" && j != "-" {
		return j
	}
	return f.Name
}

type rule struct {
	name  string
	check func(v reflect.Value) (ok bool, msg string)
}

func compileValue(t reflect.Type, n *spec, isParam bool, seen map[reflect.Type]bool) (vnode, error) {
	var rules []rule
	required := false
	if n != nil {
		required = n.required && !isParam // parameters: the binder enforces presence
		base := t
		if base.Kind() == reflect.Pointer {
			base = base.Elem()
		}
		for _, rs := range n.rules {
			r, err := buildRule(base, rs)
			if err != nil {
				return nil, err
			}
			rules = append(rules, r)
		}
		if len(n.enum) > 0 {
			enum := n.enum
			rules = append(rules, rule{"oneof", func(v reflect.Value) (bool, string) {
				got := fmt.Sprint(v.Interface())
				for _, o := range enum {
					if o == got {
						return true, ""
					}
				}
				return false, "must be one of [" + strings.Join(enum, ", ") + "]"
			}})
		}
	}
	// Descend into nested values.
	var inner, elemInner vnode
	base := t
	if base.Kind() == reflect.Pointer {
		base = base.Elem()
	}
	var err error
	switch {
	case base.Kind() == reflect.Struct && base != timeType:
		inner, err = compileStruct(base, seen)
	case base.Kind() == reflect.Slice:
		e := base.Elem()
		if e.Kind() == reflect.Pointer {
			e = e.Elem()
		}
		if e.Kind() == reflect.Struct && e != timeType {
			elemInner, err = compileStruct(e, seen)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 && !required && inner == nil && elemInner == nil {
		return nil, nil
	}
	return func(v reflect.Value, path, in string, out *[]Violation) {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if required {
					*out = append(*out, Violation{Field: path, In: in, Rule: "required", Message: "is required"})
				}
				return
			}
			v = v.Elem()
		}
		if required && v.IsZero() {
			*out = append(*out, Violation{Field: path, In: in, Rule: "required", Message: "is required"})
			return
		}
		if v.Kind() == reflect.String && v.Len() == 0 && !required {
			return
		}
		for _, r := range rules {
			if ok, msg := r.check(v); !ok {
				*out = append(*out, Violation{Field: path, In: in, Rule: r.name, Message: msg})
			}
		}
		if inner != nil {
			inner(v, path, in, out)
		}
		if elemInner != nil {
			for i := range v.Len() {
				e := v.Index(i)
				if e.Kind() == reflect.Pointer {
					if e.IsNil() {
						continue
					}
					e = e.Elem()
				}
				elemInner(e, path+"["+strconv.Itoa(i)+"]", in, out)
			}
		}
	}, nil
}

func buildRule(t reflect.Type, rs ruleSpec) (rule, error) {
	switch rs.name {
	case "min", "max":
		lim, ok := toFloat(reflect.ValueOf(rs.arg))
		if !ok {
			return rule{}, fmt.Errorf("%s needs a number or duration, got %s", rs.name, t)
		}
		if _, ok := toFloat(reflect.Zero(t)); !ok {
			return rule{}, fmt.Errorf("%s is not valid on %s (use MinLen/MaxLen for strings, slices and maps)", rs.name, t)
		}
		label := formatValue(rs.arg)
		return rule{rs.name, func(v reflect.Value) (bool, string) {
			got, _ := toFloat(v)
			if rs.name == "min" {
				return got >= lim, "must be at least " + label
			}
			return got <= lim, "must be at most " + label
		}}, nil
	case "minlen", "maxlen", "len":
		switch t.Kind() {
		case reflect.String, reflect.Slice, reflect.Map, reflect.Array:
		default:
			return rule{}, fmt.Errorf("%s is not valid on %s", rs.name, t)
		}
		n := rs.arg.(int)
		unit := " items"
		if t.Kind() == reflect.String {
			unit = " characters"
		}
		return rule{rs.name, func(v reflect.Value) (bool, string) {
			l := v.Len()
			if v.Kind() == reflect.String {
				l = utf8.RuneCountInString(v.String())
			}
			switch rs.name {
			case "minlen":
				return l >= n, fmt.Sprintf("must be at least %d%s", n, unit)
			case "maxlen":
				return l <= n, fmt.Sprintf("must be at most %d%s", n, unit)
			}
			return l == n, fmt.Sprintf("must be exactly %d%s", n, unit)
		}}, nil
	case "email", "url", "uuid":
		if t.Kind() != reflect.String {
			return rule{}, fmt.Errorf("%s requires a string field, got %s", rs.name, t)
		}
		return rule{rs.name, func(v reflect.Value) (bool, string) {
			s := v.String()
			switch rs.name {
			case "email":
				a, err := mail.ParseAddress(s)
				return err == nil && a.Address == s, "must be a valid email address"
			case "url":
				u, err := url.Parse(s)
				return err == nil && u.Scheme != "" && u.Host != "", "must be an absolute URL"
			}
			return uuidRe.MatchString(s), "must be a UUID"
		}}, nil
	}
	return rule{}, fmt.Errorf("unknown rule %q", rs.name)
}

// toFloat converts any integer, unsigned, float or Duration value.
func toFloat(v reflect.Value) (float64, bool) {
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(v.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(v.Uint()), true
	case reflect.Float32, reflect.Float64:
		return v.Float(), true
	}
	return 0, false
}
