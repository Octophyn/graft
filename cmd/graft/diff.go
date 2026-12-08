package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Change is one difference between two API descriptors.
type Change struct {
	Level string // breaking | warning | info
	Where string
	What  string
}

// diffDescriptors compares two graft.api/v1 descriptors, decoded as generic
// JSON so that the CLI stays independent of the web module and tolerant of
// additive schema changes.
//
// Breaking: removed endpoints/responses, changed types or paths, new required
// request fields, removed or retyped response fields, stricter auth, narrower
// request enums, changed error statuses.
func diffDescriptors(oldD, newD map[string]any) []Change {
	d := &differ{oldTypes: obj(oldD["types"]), newTypes: obj(newD["types"])}
	d.classifyTypes(oldD, newD)

	oldEps, newEps := endpointIndex(oldD), endpointIndex(newD)
	for _, key := range sortedKeys(oldEps) {
		o := oldEps[key]
		n, ok := newEps[key]
		if !ok {
			d.add("breaking", key, "endpoint removed")
			continue
		}
		d.endpoint(key, o, n)
	}
	for _, key := range sortedKeys(newEps) {
		if _, ok := oldEps[key]; !ok {
			d.add("info", key, "endpoint added")
		}
	}
	d.rpc(oldD, newD)
	d.topics(oldD, newD)
	d.jobs(oldD, newD)
	d.events(oldD, newD)
	d.errorCatalog(oldD, newD)
	d.types()

	sort.SliceStable(d.out, func(i, j int) bool {
		if r1, r2 := rank(d.out[i].Level), rank(d.out[j].Level); r1 != r2 {
			return r1 < r2
		}
		return d.out[i].Where < d.out[j].Where
	})
	return d.out
}

func rank(level string) int {
	switch level {
	case "breaking":
		return 0
	case "warning":
		return 1
	}
	return 2
}

type differ struct {
	out                []Change
	oldTypes, newTypes map[string]any
	reqTypes, resTypes map[string]bool // types reachable from request / response positions (in either version)
}

func (d *differ) add(level, where, what string) { d.out = append(d.out, Change{level, where, what}) }

func endpointKey(e map[string]any) string {
	if n := str(e["name"]); n != "" {
		return n
	}
	return str(e["method"]) + " " + str(e["path"])
}

func endpointIndex(d map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, e := range list(d["endpoints"]) {
		m := obj(e)
		out[endpointKey(m)] = m
	}
	return out
}

func (d *differ) endpoint(key string, o, n map[string]any) {
	if str(o["method"]) != str(n["method"]) || str(o["path"]) != str(n["path"]) {
		d.add("breaking", key, fmt.Sprintf("route changed from %s %s to %s %s", str(o["method"]), str(o["path"]), str(n["method"]), str(n["path"])))
	}
	// request side: parameters and body fields
	of, nf := paramFields(o), paramFields(n)
	d.fields("request", key, of, nf)

	// responses by status
	or, nr := byStatus(o["responses"]), byStatus(n["responses"])
	for _, st := range sortedKeys(or) {
		if _, ok := nr[st]; !ok {
			d.add("breaking", key, "response "+st+" removed")
			continue
		}
		if ot, nt := str(or[st]["type"]), str(nr[st]["type"]); ot != nt {
			d.add("breaking", key, fmt.Sprintf("response %s body type changed from %q to %q", st, ot, nt))
		}
	}
	for _, st := range sortedKeys(nr) {
		if _, ok := or[st]; !ok {
			d.add("info", key, "response "+st+" added")
		}
	}
	d.auth(key, o, n)
	// lifecycle
	if o["deprecated"] == nil && n["deprecated"] != nil {
		d.add("info", key, "deprecated"+replacementNote(obj(n["deprecated"])))
	}
	if o["deprecated"] != nil && n["deprecated"] == nil {
		d.add("info", key, "no longer deprecated")
	}
	// behaviour
	if ot, nt := str(obj(o["behaviour"])["timeout"]), str(obj(n["behaviour"])["timeout"]); ot != nt {
		d.add("warning", key, fmt.Sprintf("timeout changed from %q to %q", ot, nt))
	}
	// errors this endpoint can return
	oe, ne := strSet(o["errors"]), strSet(n["errors"])
	for _, c := range sortedKeys(ne) {
		if !oe[c] {
			d.add("info", key, "can now return error "+c+" (clients may need to handle it)")
		}
	}
	for _, c := range sortedKeys(oe) {
		if !ne[c] {
			d.add("info", key, "no longer returns error "+c)
		}
	}
}

// auth compares the access declarations of an endpoint or a gRPC method.
func (d *differ) auth(key string, o, n map[string]any) {
	oa, na := o["auth"], n["auth"]
	switch {
	case oa == nil && na != nil:
		d.add("breaking", key, "authentication now required")
	case oa != nil && na == nil:
		d.add("info", key, "authentication no longer required")
	case oa != nil && na != nil:
		os, ns := strSet(obj(oa)["scopes"]), strSet(obj(na)["scopes"])
		for _, s := range sortedKeys(ns) {
			if !os[s] {
				d.add("breaking", key, "new required scope "+s)
			}
		}
	}
	if ot, nt := str(o["tenant"]), str(n["tenant"]); ot != nt && nt == "required" {
		d.add("breaking", key, "a tenant is now required")
	}
}

func replacementNote(dep map[string]any) string {
	var parts []string
	if s := str(dep["sunset"]); s != "" {
		parts = append(parts, "sunset "+s)
	}
	if r := str(dep["replacement"]); r != "" {
		parts = append(parts, "use "+r)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// paramFields returns the request-side fields keyed by "in:name", with body
// fields included.
func paramFields(e map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, p := range list(e["params"]) {
		m := obj(p)
		out[str(m["in"])+":"+str(m["name"])] = m
	}
	if body := obj(e["body"]); body != nil {
		for _, p := range list(body["fields"]) {
			m := obj(p)
			out["body:"+str(m["name"])] = m
		}
		if len(list(body["fields"])) == 0 && str(body["type"]) != "" {
			out["body:"] = map[string]any{"name": "(body)", "type": body["type"]}
		}
	}
	return out
}

func byStatus(v any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, r := range list(v) {
		m := obj(r)
		out[fmt.Sprint(m["status"])] = m
	}
	return out
}

// fields compares two sets of fields. side is "request" (a client sends them)
// or "response" (a client reads them).
func (d *differ) fields(side, where string, o, n map[string]map[string]any) {
	for _, k := range sortedKeys(o) {
		of := o[k]
		nf, ok := n[k]
		label := fieldLabel(k, of)
		if !ok {
			if side == "response" {
				d.add("breaking", where, "response field removed: "+label)
			} else {
				d.add("info", where, "request field removed (now ignored): "+label)
			}
			continue
		}
		if ot, nt := str(of["type"]), str(nf["type"]); ot != nt {
			d.add("breaking", where, fmt.Sprintf("%s type changed from %s to %s", label, ot, nt))
		}
		onull, nnull := boolean(of["nullable"]), boolean(nf["nullable"])
		if side == "response" && !onull && nnull {
			d.add("breaking", where, label+" can now be null")
		}
		if side == "request" {
			if !boolean(of["required"]) && boolean(nf["required"]) && str(nf["default"]) == "" {
				d.add("breaking", where, label+" is now required")
			}
			oe, ne := strSet(of["enum"]), strSet(nf["enum"])
			if len(oe) > 0 || len(ne) > 0 {
				for _, v := range sortedKeys(oe) {
					if !ne[v] && len(ne) > 0 {
						d.add("breaking", where, fmt.Sprintf("%s no longer accepts %q", label, v))
					}
				}
				if len(oe) == 0 && len(ne) > 0 {
					d.add("breaking", where, label+" is now restricted to an enum")
				}
			}
			if strings.Join(strList(of["rules"]), ",") != strings.Join(strList(nf["rules"]), ",") {
				d.add("warning", where, fmt.Sprintf("%s rules changed from [%s] to [%s]", label,
					strings.Join(strList(of["rules"]), ", "), strings.Join(strList(nf["rules"]), ", ")))
			}
		} else if oe, ne := strSet(of["enum"]), strSet(nf["enum"]); len(ne) > len(oe) && len(oe) > 0 {
			d.add("warning", where, label+" can return new enum values; clients with exhaustive switches may break")
		}
	}
	for _, k := range sortedKeys(n) {
		if _, ok := o[k]; ok {
			continue
		}
		nf := n[k]
		label := fieldLabel(k, nf)
		if side == "request" && boolean(nf["required"]) && str(nf["default"]) == "" {
			d.add("breaking", where, "new required request field: "+label)
		} else {
			d.add("info", where, side+" field added: "+label)
		}
	}
}

func fieldLabel(key string, f map[string]any) string {
	in, name, _ := strings.Cut(key, ":")
	switch in {
	case "body":
		return "body." + name
	case "field":
		return "field " + name
	}
	return in + " " + name
}

func (d *differ) errorCatalog(o, n map[string]any) {
	oe, ne := errorIndex(o), errorIndex(n)
	for _, code := range sortedKeys(oe) {
		if nv, ok := ne[code]; ok && fmt.Sprint(oe[code]["status"]) != fmt.Sprint(nv["status"]) {
			d.add("breaking", "error "+code, fmt.Sprintf("status changed from %v to %v", oe[code]["status"], nv["status"]))
		}
	}
	for _, code := range sortedKeys(ne) {
		if _, ok := oe[code]; !ok {
			d.add("info", "error "+code, "added to the catalog")
		}
	}
}

func errorIndex(d map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, e := range list(d["errors"]) {
		m := obj(e)
		out[str(m["code"])] = m
	}
	return out
}

var typeToken = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.<>,]*`)

// classifyTypes finds which named types are used in request positions
// (bodies, params) and which in response positions, across both versions,
// following fields transitively.
func (d *differ) classifyTypes(versions ...map[string]any) {
	d.reqTypes, d.resTypes = map[string]bool{}, map[string]bool{}
	for _, v := range versions {
		types := obj(v["types"])
		var walk func(expr string, into map[string]bool)
		walk = func(expr string, into map[string]bool) {
			for _, tok := range typeToken.FindAllString(expr, -1) {
				td, ok := types[tok]
				if !ok || into[tok] {
					continue
				}
				into[tok] = true
				for _, f := range list(obj(td)["fields"]) {
					walk(str(obj(f)["type"]), into)
				}
			}
		}
		for _, e := range list(v["endpoints"]) {
			m := obj(e)
			for _, p := range list(m["params"]) {
				walk(str(obj(p)["type"]), d.reqTypes)
			}
			if b := obj(m["body"]); b != nil {
				walk(str(b["type"]), d.reqTypes)
				for _, f := range list(b["fields"]) {
					walk(str(obj(f)["type"]), d.reqTypes)
				}
			}
			for _, r := range list(m["responses"]) {
				walk(str(obj(r)["type"]), d.resTypes)
			}
		}
		for _, r := range list(v["rpc"]) {
			walk(str(obj(r)["request"]), d.reqTypes)
			walk(str(obj(r)["response"]), d.resTypes)
		}
		// A message or a job payload is written by one side and read by the
		// other (a job already queued is read by the next release): both.
		for _, t := range list(v["topics"]) {
			walk(str(obj(t)["message"]), d.reqTypes)
			walk(str(obj(t)["message"]), d.resTypes)
		}
		for _, j := range list(v["jobs"]) {
			walk(str(obj(j)["payload"]), d.reqTypes)
			walk(str(obj(j)["payload"]), d.resTypes)
		}
	}
}

func (d *differ) types() {
	for _, name := range sortedKeys(d.oldTypes) {
		o := obj(d.oldTypes[name])
		nraw, ok := d.newTypes[name]
		if !ok {
			d.add("info", "type "+name, "removed")
			continue
		}
		n := obj(nraw)
		of, nf := typeFields(o), typeFields(n)
		if d.resTypes[name] {
			d.fields("response", "type "+name, of, nf)
		}
		if d.reqTypes[name] {
			d.fields("request", "type "+name, of, nf)
		}
		if !d.resTypes[name] && !d.reqTypes[name] {
			d.fields("response", "type "+name, of, nf) // unreferenced: treat as public output
		}
	}
	for _, name := range sortedKeys(d.newTypes) {
		if _, ok := d.oldTypes[name]; !ok {
			d.add("info", "type "+name, "added")
		}
	}
	// A type used both ways reports every change twice; collapse duplicates.
	seen := map[string]bool{}
	out := d.out[:0]
	for _, c := range d.out {
		k := c.Level + "|" + c.Where + "|" + c.What
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	d.out = out
}

func typeFields(t map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, f := range list(t["fields"]) {
		m := obj(f)
		out["field:"+str(m["name"])] = m
	}
	return out
}

// ---- generic JSON helpers

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func list(v any) []any         { l, _ := v.([]any); return l }
func str(v any) string         { s, _ := v.(string); return s }
func boolean(v any) bool       { b, _ := v.(bool); return b }

func strList(v any) []string {
	var out []string
	for _, x := range list(v) {
		out = append(out, str(x))
	}
	return out
}

func strSet(v any) map[string]bool {
	out := map[string]bool{}
	for _, s := range strList(v) {
		out[s] = true
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
