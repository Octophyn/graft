package avro

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/linkedin/goavro/v2"
)

// toNative turns a Go value into goavro's native form for schema n: records
// are maps keyed by field name (from `avro:"name"` tags, else the field name
// as written, else lower-cased), unions are wrapped with their branch name.
func toNative(n *node, v reflect.Value) (any, error) {
	for v.Kind() == reflect.Interface && !v.IsNil() {
		v = v.Elem()
	}
	if n.kind == "union" {
		return unionToNative(n, v)
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			if n.kind == "null" {
				return nil, nil
			}
			return nil, fmt.Errorf("a nil %s for the non-null type %s", v.Type(), n.kind)
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		if n.kind == "null" {
			return nil, nil
		}
		return nil, fmt.Errorf("no value for type %s", n.kind)
	}
	if t, ok := v.Interface().(time.Time); ok { // logical timestamp and date types
		return t, nil
	}
	switch n.kind {
	case "null":
		return nil, nil
	case "boolean":
		if v.Kind() == reflect.Bool {
			return v.Bool(), nil
		}
	case "int":
		if isInt(v) {
			return int32(v.Int()), nil
		}
		if isUint(v) {
			return int32(v.Uint()), nil
		}
	case "long":
		if isInt(v) {
			return v.Int(), nil
		}
		if isUint(v) {
			return int64(v.Uint()), nil
		}
	case "float":
		if isFloat(v) {
			return float32(v.Float()), nil
		}
	case "double":
		if isFloat(v) {
			return v.Float(), nil
		}
	case "string", "enum":
		if v.Kind() == reflect.String {
			return v.String(), nil
		}
	case "bytes", "fixed":
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return v.Bytes(), nil
		}
		if v.Kind() == reflect.Array && v.Type().Elem().Kind() == reflect.Uint8 {
			b := make([]byte, v.Len())
			reflect.Copy(reflect.ValueOf(b), v)
			return b, nil
		}
	case "array":
		if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
			out := make([]any, v.Len())
			for i := range out {
				x, err := toNative(n.items, v.Index(i))
				if err != nil {
					return nil, fmt.Errorf("[%d]: %w", i, err)
				}
				out[i] = x
			}
			return out, nil
		}
	case "map":
		if v.Kind() == reflect.Map && v.Type().Key().Kind() == reflect.String {
			out := make(map[string]any, v.Len())
			it := v.MapRange()
			for it.Next() {
				x, err := toNative(n.values, it.Value())
				if err != nil {
					return nil, fmt.Errorf("[%q]: %w", it.Key().String(), err)
				}
				out[it.Key().String()] = x
			}
			return out, nil
		}
	case "record":
		if v.Kind() == reflect.Struct {
			out := make(map[string]any, len(n.fields))
			for _, f := range n.fields {
				fv, ok := structField(v, f.name)
				if !ok {
					continue // goavro uses the field's default, or reports it missing
				}
				x, err := toNative(f.typ, fv)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", f.name, err)
				}
				out[f.name] = x
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("a %s cannot be written as Avro %s", v.Type(), n.kind)
}

func unionToNative(n *node, v reflect.Value) (any, error) {
	isNil := !v.IsValid() || ((v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface || v.Kind() == reflect.Slice || v.Kind() == reflect.Map) && v.IsNil())
	if isNil {
		for _, b := range n.branches {
			if b.kind == "null" {
				return nil, nil
			}
		}
		return nil, fmt.Errorf("nil for a union without null")
	}
	for _, b := range n.branches {
		if b.kind == "null" {
			continue
		}
		if x, err := toNative(b, v); err == nil {
			return goavro.Union(branchName(b), x), nil
		}
	}
	return nil, fmt.Errorf("a %s matches no branch of the union", v.Type())
}

func branchName(b *node) string {
	if b.name != "" {
		return b.name
	}
	if b.logical != "" {
		return b.kind + "." + b.logical
	}
	return b.kind
}

// fromNative stores goavro's native value x for schema n into v.
func fromNative(n *node, x any, v reflect.Value) error {
	if n.kind == "union" {
		if x == nil {
			v.Set(reflect.Zero(v.Type()))
			return nil
		}
		m, ok := x.(map[string]any)
		if !ok || len(m) != 1 {
			return fmt.Errorf("a union value of %T", x)
		}
		for name, inner := range m {
			for _, b := range n.branches {
				if branchName(b) == name {
					return fromNative(b, inner, v)
				}
			}
			return fmt.Errorf("unknown union branch %q", name)
		}
	}
	if x == nil {
		v.Set(reflect.Zero(v.Type()))
		return nil
	}
	if v.Kind() == reflect.Pointer {
		p := reflect.New(v.Type().Elem())
		if err := fromNative(n, x, p.Elem()); err != nil {
			return err
		}
		v.Set(p)
		return nil
	}
	if v.Kind() == reflect.Interface && v.NumMethod() == 0 {
		v.Set(reflect.ValueOf(x))
		return nil
	}
	xv := reflect.ValueOf(x)
	switch n.kind {
	case "record":
		m, ok := x.(map[string]any)
		if !ok || v.Kind() != reflect.Struct {
			break
		}
		for _, f := range n.fields {
			fv, ok := structField(v, f.name)
			if !ok {
				continue // a field the Go type does not have
			}
			if err := fromNative(f.typ, m[f.name], fv); err != nil {
				return fmt.Errorf("%s: %w", f.name, err)
			}
		}
		return nil
	case "array":
		items, ok := x.([]any)
		if !ok || v.Kind() != reflect.Slice {
			break
		}
		s := reflect.MakeSlice(v.Type(), len(items), len(items))
		for i, it := range items {
			if err := fromNative(n.items, it, s.Index(i)); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		v.Set(s)
		return nil
	case "map":
		m, ok := x.(map[string]any)
		if !ok || v.Kind() != reflect.Map || v.Type().Key().Kind() != reflect.String {
			break
		}
		out := reflect.MakeMapWithSize(v.Type(), len(m))
		for k, it := range m {
			ev := reflect.New(v.Type().Elem()).Elem()
			if err := fromNative(n.values, it, ev); err != nil {
				return fmt.Errorf("[%q]: %w", k, err)
			}
			out.SetMapIndex(reflect.ValueOf(k).Convert(v.Type().Key()), ev)
		}
		v.Set(out)
		return nil
	case "fixed", "bytes":
		b, ok := x.([]byte)
		if !ok {
			break
		}
		if v.Kind() == reflect.Array && v.Type().Elem().Kind() == reflect.Uint8 && v.Len() == len(b) {
			reflect.Copy(v, reflect.ValueOf(b))
			return nil
		}
		if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes(append([]byte(nil), b...))
			return nil
		}
	}
	switch {
	case xv.Type().AssignableTo(v.Type()):
		v.Set(xv)
		return nil
	case isNumber(xv) && (isInt(v) || isUint(v) || isFloat(v)):
		v.Set(xv.Convert(v.Type()))
		return nil
	case xv.Kind() == reflect.String && v.Kind() == reflect.String:
		v.SetString(xv.String())
		return nil
	}
	return fmt.Errorf("Avro %s (%T) cannot be read into a %s", n.kind, x, v.Type())
}

// structField finds the struct field an Avro field maps to.
func structField(v reflect.Value, name string) (reflect.Value, bool) {
	t := v.Type()
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag, _, _ := strings.Cut(sf.Tag.Get("avro"), ",")
		if tag == "-" {
			continue
		}
		if tag == name || (tag == "" && (sf.Name == name || strings.EqualFold(sf.Name, name))) {
			return v.Field(i), true
		}
	}
	return reflect.Value{}, false
}

func isInt(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return true
	}
	return false
}

func isUint(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

func isFloat(v reflect.Value) bool { return v.Kind() == reflect.Float32 || v.Kind() == reflect.Float64 }

func isNumber(v reflect.Value) bool { return isInt(v) || isUint(v) || isFloat(v) }
