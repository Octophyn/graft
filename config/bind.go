package config

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	durationType = reflect.TypeFor[time.Duration]()
	timeType     = reflect.TypeFor[time.Time]()
)

// Validator can be implemented by a config struct for cross-field checks.
type Validator interface{ Validate() error }

// Bind fills a new T from section (e.g. "server"). Use "" for the root.
func Bind[T any](c *Config, section string) (T, error) {
	var t T
	err := c.Bind(section, &t)
	return t, err
}

// Bind fills target (a pointer to a struct) from section. Every problem is
// reported together.
func (c *Config) Bind(section string, target any) error {
	v := reflect.ValueOf(target)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("config: Bind target must be a pointer to a struct, got %T", target)
	}
	var errs []error
	if err := c.notAValue(strings.ToLower(section)); err != nil {
		errs = append(errs, err)
	}
	c.bindStruct(v.Elem(), strings.ToLower(section), &errs)
	if len(errs) == 0 {
		if val, ok := target.(Validator); ok {
			if err := val.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", orRoot(section), err))
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("config: invalid %q:\n  %w", orRoot(section), joinLines(errs))
	}
	return nil
}

func orRoot(s string) string {
	if s == "" {
		return "<root>"
	}
	return s
}

func joinLines(errs []error) error {
	msgs := make([]string, len(errs))
	for i, e := range errs {
		msgs[i] = e.Error()
	}
	return errors.New(strings.Join(msgs, "\n  "))
}

func (c *Config) bindStruct(v reflect.Value, prefix string, errs *[]error) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := f.Tag.Get("config")
		if name == "-" {
			continue
		}
		if name == "" {
			name = snake(f.Name)
		}
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		fv := v.Field(i)
		if f.Type.Kind() == reflect.Struct && f.Type != timeType {
			if err := c.notAValue(key); err != nil {
				*errs = append(*errs, err)
			}
			c.bindStruct(fv, key, errs)
			continue
		}
		if err := c.bindLeaf(fv, f, key); err != nil {
			*errs = append(*errs, fmt.Errorf("%s: %w", key, err))
		}
	}
}

// notAValue reports a section that a source sets to a plain value
// ("server.docs: on" where server.docs has keys of its own): left alone, the
// value would be silently ignored and the section bound from its defaults.
// Sources are flattened to their leaves, so a value found at a section's own
// key is always such a value; an empty YAML section (null) is allowed.
func (c *Config) notAValue(key string) error {
	if key == "" {
		return nil
	}
	raw, source, found, secret, err := c.lookup(key)
	if err != nil {
		return err
	}
	if !found || raw == nil {
		return nil
	}
	if secret {
		raw = "(not shown: secret)"
	}
	return fmt.Errorf("%s: is a section (set its keys, %s.<name>), but %s gives it the value %v", key, key, source, raw)
}

func (c *Config) bindLeaf(fv reflect.Value, f reflect.StructField, key string) error {
	raw, source, found, fromSecret, err := c.lookup(key)
	if err != nil {
		return err
	}
	if !found {
		if def, ok := f.Tag.Lookup("default"); ok {
			raw, source, found = def, "default", true
		}
	}
	secret := f.Tag.Get("secret") == "true" || fromSecret
	if found {
		if err := setValue(fv, raw); err != nil {
			if secret { // the message would quote the value, and the error goes to the logs
				return fmt.Errorf("invalid value (not shown: secret) (from %s)", source)
			}
			return fmt.Errorf("%w (from %s)", err, source)
		}
	} else {
		source = "unset"
	}
	display := fmt.Sprint(fv.Interface())
	if secret {
		display = "******"
	}
	c.record(Entry{Key: key, Value: display, Source: source})
	return validate(fv, found, f.Tag.Get("validate"), secret)
}

func setValue(fv reflect.Value, raw any) error {
	if fv.Type() == durationType {
		d, err := time.ParseDuration(strings.TrimSpace(fmt.Sprint(raw)))
		if err != nil {
			return fmt.Errorf("invalid duration %v", raw)
		}
		fv.SetInt(int64(d))
		return nil
	}
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(fmt.Sprint(raw))
	case reflect.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(fmt.Sprint(raw)))
		if err != nil {
			return fmt.Errorf("invalid bool %v", raw)
		}
		fv.SetBool(b)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(raw)), 10, fv.Type().Bits())
		if err != nil {
			return fmt.Errorf("invalid integer %v", raw)
		}
		fv.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(strings.TrimSpace(fmt.Sprint(raw)), 10, fv.Type().Bits())
		if err != nil {
			return fmt.Errorf("invalid unsigned integer %v", raw)
		}
		fv.SetUint(n)
	case reflect.Float32, reflect.Float64:
		n, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(raw)), fv.Type().Bits())
		if err != nil {
			return fmt.Errorf("invalid number %v", raw)
		}
		fv.SetFloat(n)
	case reflect.Slice:
		if fv.Type().Elem().Kind() != reflect.String {
			return fmt.Errorf("unsupported slice type %s", fv.Type())
		}
		var items []string
		switch t := raw.(type) {
		case []string:
			items = append(items, t...)
		case []any:
			for _, e := range t {
				items = append(items, fmt.Sprint(e))
			}
		case string:
			for _, p := range strings.Split(t, ",") {
				if p = strings.TrimSpace(p); p != "" {
					items = append(items, p)
				}
			}
		default:
			items = []string{fmt.Sprint(raw)}
		}
		fv.Set(reflect.ValueOf(items).Convert(fv.Type()))
	default:
		return fmt.Errorf("unsupported field type %s", fv.Type())
	}
	return nil
}

// validate applies `validate:"required,min=1,max=10,oneof=a b"`.
func validate(fv reflect.Value, provided bool, rules string, secret bool) error {
	if rules == "" {
		return nil
	}
	for _, rule := range strings.Split(rules, ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(rule), "=")
		switch name {
		case "required":
			if !provided {
				return errors.New("is required")
			}
		case "min", "max":
			if !provided {
				continue
			}
			cmp, err := compare(fv, arg)
			if err != nil {
				return fmt.Errorf("bad %s rule: %w", name, err)
			}
			if name == "min" && cmp < 0 {
				return fmt.Errorf("must be at least %s", arg)
			}
			if name == "max" && cmp > 0 {
				return fmt.Errorf("must be at most %s", arg)
			}
		case "oneof":
			if !provided {
				continue
			}
			got := fmt.Sprint(fv.Interface())
			ok := false
			for _, o := range strings.Fields(arg) {
				ok = ok || o == got
			}
			if !ok {
				if secret { // never echo a secret back into an error message
					return fmt.Errorf("must be one of [%s]", arg)
				}
				return fmt.Errorf("must be one of [%s], got %q", arg, got)
			}
		default:
			return fmt.Errorf("unknown validation rule %q", name)
		}
	}
	return nil
}

// compare returns sign of (value - limit). Strings and slices compare by length.
func compare(fv reflect.Value, limit string) (int, error) {
	var got, lim float64
	switch {
	case fv.Type() == durationType:
		d, err := time.ParseDuration(limit)
		if err != nil {
			return 0, err
		}
		got, lim = float64(fv.Int()), float64(d)
	default:
		l, err := strconv.ParseFloat(limit, 64)
		if err != nil {
			return 0, err
		}
		lim = l
		switch fv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			got = float64(fv.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			got = float64(fv.Uint())
		case reflect.Float32, reflect.Float64:
			got = fv.Float()
		case reflect.String, reflect.Slice:
			got = float64(fv.Len())
		default:
			return 0, fmt.Errorf("min/max not supported on %s", fv.Type())
		}
	}
	switch {
	case got < lim:
		return -1, nil
	case got > lim:
		return 1, nil
	}
	return 0, nil
}

// snake converts GracefulShutdown -> graceful_shutdown, HTTPPort -> http_port.
func snake(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if unicode.IsUpper(c) {
			if i > 0 && (unicode.IsLower(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
				b.WriteByte('_')
			}
			c = unicode.ToLower(c)
		}
		b.WriteRune(c)
	}
	return b.String()
}
