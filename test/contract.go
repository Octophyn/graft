package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Octophyn/graft/web"
)

// ExpectContract checks the response against the application's own typed API
// declaration (the descriptor behind Graft Docs), so a handler that drifts from
// what it declares fails its test:
//
//   - the request must match a declared endpoint;
//   - the status must be one the endpoint declares (its success status and
//     extra responses, its declared failures, or a framework error such as 400
//     or 401);
//   - a Server-Sent Events stream must carry events of the declared type;
//   - a JSON body must be the response envelope, and its data must have the
//     declared shape: no undeclared fields, values of the declared types, and
//     null only where the field is nullable;
//   - an error body must be a failure envelope with a code from the error
//     catalog.
//
// Fields omitted from the body are not flagged, because the descriptor cannot
// tell a field that is always present from one tagged omitempty.
func (r *Response) ExpectContract() *Response {
	r.a.t.Helper()
	if problems := r.Contract(); len(problems) > 0 {
		r.a.t.Fatalf("test: %s breaks the API contract:\n  - %s\n%s", r, strings.Join(problems, "\n  - "), r.Text())
	}
	return r
}

// Contract returns the contract violations of the response (see
// ExpectContract), empty when it conforms.
func (r *Response) Contract() []string {
	if r.a.docs == nil {
		return []string{"the application has no web.Docs component (install web.Module())"}
	}
	d := r.a.descriptor()
	ep := matchEndpoint(d, r.Method, r.Path)
	if ep == nil {
		if r.Status == 404 || r.Status == 405 {
			return nil // asking for something that does not exist is answered with a standard error
		}
		return []string{fmt.Sprintf("no declared endpoint for %s %s", r.Method, r.Path)}
	}
	var out []string
	allowed := map[int]string{}
	for _, rs := range ep.Responses {
		allowed[rs.Status] = rs.Type
	}
	codes := map[string]web.ErrorDoc{}
	for _, e := range d.Errors {
		codes[e.Code] = e
		if e.Standard {
			allowed[e.Status] = allowedType(allowed, e.Status)
		}
	}
	for _, c := range ep.Errors {
		if e, ok := codes[c]; ok {
			allowed[e.Status] = allowedType(allowed, e.Status)
		}
	}
	typ, ok := allowed[r.Status]
	if !ok {
		var have []int
		for s := range allowed {
			have = append(have, s)
		}
		sort.Ints(have)
		return []string{fmt.Sprintf("%s declares no %d response (declared: %v)", ep.Name, r.Status, have)}
	}

	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "application/json"):
		var env struct {
			web.Envelope[json.RawMessage]
			keys map[string]json.RawMessage
		}
		if err := json.Unmarshal(r.Body, &env.Envelope); err != nil {
			return []string{"the body is not a response envelope: " + err.Error()}
		}
		_ = json.Unmarshal(r.Body, &env.keys)
		for _, k := range []string{"status", "msg", "code", "request_id", "trace_id", "data"} {
			if _, ok := env.keys[k]; !ok {
				out = append(out, fmt.Sprintf("the envelope has no %q field", k))
			}
		}
		failed := r.Status >= 400
		switch {
		case failed && env.Status != web.StatusFailure:
			out = append(out, fmt.Sprintf("a %d response must be a failure envelope, got status %q", r.Status, env.Status))
		case !failed && env.Status != web.StatusSuccess:
			out = append(out, fmt.Sprintf("a %d response must be a success envelope, got status %q", r.Status, env.Status))
		}
		if failed {
			if env.Code != "" {
				if _, known := codes[env.Code]; !known {
					out = append(out, fmt.Sprintf("error code %q is not in the error catalog", env.Code))
				}
			}
			break
		}
		if env.Code != web.CodeOK {
			out = append(out, fmt.Sprintf("a success envelope has code %q, want %s", env.Code, web.CodeOK))
		}
		if typ == "" {
			if d := bytes.TrimSpace(env.Data); len(d) > 0 && string(d) != "null" {
				out = append(out, "declares no body for this status, but the envelope carries data")
			}
			break
		}
		dec := json.NewDecoder(bytes.NewReader(env.Data))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			out = append(out, "the envelope's data is not valid JSON: "+err.Error())
			break
		}
		out = append(out, checkValue(d, "$.data", v, typ, false)...)
	case typ != "" && strings.HasPrefix(ct, "text/event-stream"):
		for i, ev := range parseEvents(string(r.Body)) {
			var env web.Envelope[json.RawMessage]
			if err := json.Unmarshal([]byte(ev.Data), &env); err != nil {
				out = append(out, fmt.Sprintf("event %d is not a response envelope: %v", i, err))
				continue
			}
			if ev.Name == "error" {
				if env.Status != web.StatusFailure {
					out = append(out, fmt.Sprintf("event %d is an error event but not a failure envelope", i))
				}
				continue // the in-band failure message
			}
			if typ == "string" || typ == "bytes" {
				continue // events that are plain text
			}
			dec := json.NewDecoder(bytes.NewReader(env.Data))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err != nil {
				out = append(out, fmt.Sprintf("event %d's data is not valid JSON: %v", i, err))
				continue
			}
			out = append(out, checkValue(d, fmt.Sprintf("$.events[%d].data", i), v, typ, false)...)
		}
	case typ != "" && len(r.Body) == 0 && r.Status != 204 && r.Status != 304:
		out = append(out, fmt.Sprintf("declares a %s body but the response is empty", typ))
	}
	return out
}

func allowedType(m map[int]string, status int) string { return m[status] }

// Descriptor returns the application's API descriptor (what Graft Docs shows),
// for tests that assert on how endpoints are declared. It fails the test when the
// application has no web.Docs component.
func (a *App) Descriptor() *web.Descriptor {
	a.t.Helper()
	if a.docs == nil {
		a.t.Fatal("test: the application has no web.Docs component (install web.Module())")
	}
	return a.descriptor()
}

func (a *App) descriptor() *web.Descriptor {
	a.descOnce.Do(func() { a.desc = a.docs.Descriptor() })
	return a.desc
}

// matchEndpoint finds the endpoint whose path pattern matches the request,
// preferring the one with the most literal segments.
func matchEndpoint(d *web.Descriptor, method, path string) *web.EndpointDoc {
	var best *web.EndpointDoc
	bestScore := -1
	segs := splitPath(path)
	for i := range d.Endpoints {
		e := &d.Endpoints[i]
		if e.Method != "" && e.Method != method {
			continue
		}
		if score, ok := matchPattern(splitPath(e.Path), segs); ok && score > bestScore {
			best, bestScore = e, score
		}
	}
	return best
}

func splitPath(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
}

func matchPattern(pattern, segs []string) (score int, ok bool) {
	for i, p := range pattern {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "...}") {
			return score, i <= len(segs)
		}
		if i >= len(segs) {
			return 0, false
		}
		switch {
		case strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}"):
		case p == segs[i]:
			score++
		default:
			return 0, false
		}
	}
	return score, len(pattern) == len(segs)
}

// checkValue validates a decoded JSON value against a descriptor type
// expression ("string", "[]User", "map[string]int", "User"...).
func checkValue(d *web.Descriptor, path string, v any, typ string, nullable bool) []string {
	if v == nil {
		if nullable || strings.HasPrefix(typ, "[]") || strings.HasPrefix(typ, "map[") || typ == "any" || typ == "bytes" {
			return nil // a nil slice or map encodes as null
		}
		return []string{fmt.Sprintf("%s is null but %s is not nullable", path, typ)}
	}
	switch {
	case typ == "any":
		return nil
	case strings.HasPrefix(typ, "[]"):
		arr, ok := v.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s should be an array (%s), got %s", path, typ, kind(v))}
		}
		var out []string
		for i, el := range arr {
			out = append(out, checkValue(d, fmt.Sprintf("%s[%d]", path, i), el, typ[2:], false)...)
		}
		return out
	case strings.HasPrefix(typ, "map["):
		obj, ok := v.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s should be an object (%s), got %s", path, typ, kind(v))}
		}
		elem := typ[strings.Index(typ, "]")+1:]
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var out []string
		for _, k := range keys {
			out = append(out, checkValue(d, path+"."+k, obj[k], elem, false)...)
		}
		return out
	}
	switch typ {
	case "string", "time", "duration", "bytes":
		if _, ok := v.(string); !ok {
			return []string{fmt.Sprintf("%s should be a string (%s), got %s", path, typ, kind(v))}
		}
		return nil
	case "bool":
		if _, ok := v.(bool); !ok {
			return []string{fmt.Sprintf("%s should be a boolean, got %s", path, kind(v))}
		}
		return nil
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		n, ok := v.(json.Number)
		if !ok {
			return []string{fmt.Sprintf("%s should be an integer (%s), got %s", path, typ, kind(v))}
		}
		if strings.ContainsAny(n.String(), ".eE") {
			return []string{fmt.Sprintf("%s should be an integer (%s), got %s", path, typ, n)}
		}
		return nil
	case "float32", "float64":
		if _, ok := v.(json.Number); !ok {
			return []string{fmt.Sprintf("%s should be a number (%s), got %s", path, typ, kind(v))}
		}
		return nil
	}
	td := d.Types[typ]
	if td == nil {
		return nil // a type the descriptor does not describe: nothing to check against
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return []string{fmt.Sprintf("%s should be an object (%s), got %s", path, typ, kind(v))}
	}
	fields := map[string]web.FieldDoc{}
	for _, f := range td.Fields {
		fields[f.Name] = f
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		f, ok := fields[k]
		if !ok {
			out = append(out, fmt.Sprintf("%s.%s is not a declared field of %s", path, k, typ))
			continue
		}
		out = append(out, checkValue(d, path+"."+k, obj[k], f.Type, f.Nullable)...)
	}
	return out
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "a string"
	case bool:
		return "a boolean"
	case json.Number:
		return "a number"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}
