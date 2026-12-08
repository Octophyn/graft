package web

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// OpenAPIVersion is the OpenAPI specification version of the API collection.
const OpenAPIVersion = "3.0.3"

// BuildOpenAPI converts an API descriptor into an OpenAPI 3 document, the
// neutral collection format Postman, Insomnia, Bruno, Swagger UI and most other
// API tools import. The result is a JSON-marshalable value.
//
// The signature is stable. The document is valid OpenAPI OpenAPIVersion and
// describes every endpoint of the descriptor; a minor release may describe it
// in more detail (more schemas, examples, extensions), so compare documents by
// what they contain, not byte for byte.
func BuildOpenAPI(d *Descriptor, cfg Config) map[string]any {
	info := map[string]any{"title": orDefault(d.App.Title, orDefault(d.App.Name, "API")), "version": orDefault(d.App.Version, "0.0.0")}
	if d.App.Description != "" {
		info["description"] = d.App.Description
	}
	servers := []map[string]any{}
	for _, s := range d.Servers {
		servers = append(servers, map[string]any{"url": s})
	}
	if len(servers) == 0 {
		host := cfg.Host
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "localhost"
		}
		port := cfg.Port
		if port == 0 {
			port = 8080
		}
		servers = append(servers, map[string]any{"url": "http://" + host + ":" + strconv.Itoa(port), "description": "local"})
	}

	envelopeProps := func(data map[string]any) map[string]any {
		return map[string]any{
			"status":     map[string]any{"type": "string", "enum": []string{StatusSuccess, StatusFailure}},
			"msg":        str(),
			"code":       str(),
			"request_id": str(),
			"trace_id":   str(),
			"data":       data,
		}
	}
	envelopeRequired := []string{"status", "msg", "code", "request_id", "trace_id", "data"}
	schemas := map[string]any{
		"Envelope": map[string]any{"type": "object", "description": "the response envelope every JSON response uses",
			"required": envelopeRequired, "properties": envelopeProps(map[string]any{"nullable": true})},
		"Violation": map[string]any{"type": "object", "required": []string{"field", "in", "message"}, "properties": map[string]any{
			"field": str(), "in": str(), "rule": str(), "message": str(),
		}},
		"Failure": map[string]any{"type": "object", "description": "a failure envelope: data is the list of violations for validation errors, the error's details otherwise, or null",
			"required": envelopeRequired, "properties": envelopeProps(map[string]any{"nullable": true, "description": "[]Violation, an object of details, or null"})},
	}
	names := make([]string, 0, len(d.Types))
	for n := range d.Types {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		schemas[schemaName(n)] = objectSchema(d.Types[n].Doc, d.Types[n].Fields, d)
	}

	paths := map[string]map[string]any{}
	hasAuth := false
	used := map[string]int{}
	tagSeen := map[string]bool{}
	for _, e := range d.Endpoints {
		m := strings.ToLower(e.Method)
		if m == "" || m == "any" {
			m = "get"
		}
		path := openAPIPath(e.Path)
		op := map[string]any{"operationId": uniqueOpID(e, used), "responses": responsesFor(e, d)}
		if e.Summary != "" {
			op["summary"] = e.Summary
		}
		desc := e.Description
		if e.Stream != nil {
			desc = strings.TrimSpace(desc + "\n\n" + streamNote(e.Stream))
		}
		if desc != "" {
			op["description"] = desc
		}
		if len(e.Tags) > 0 {
			op["tags"] = e.Tags
			for _, t := range e.Tags {
				tagSeen[t] = true
			}
		}
		if e.Deprecated != nil {
			op["deprecated"] = true
		}
		if ps := paramsFor(e, d); len(ps) > 0 {
			op["parameters"] = ps
		}
		if e.Body != nil {
			content := map[string]any{orDefault(e.Body.ContentType, "application/json"): map[string]any{"schema": bodySchema(e.Body, d)}}
			for _, f := range e.Body.Formats {
				content[f] = map[string]any{"schema": bodySchema(e.Body, d)}
			}
			op["requestBody"] = map[string]any{"required": true, "content": content}
		}
		if e.Auth != nil && !e.Public {
			op["security"] = []map[string][]string{{"bearerAuth": scopesOf(e.Auth)}}
			hasAuth = true
		}
		if paths[path] == nil {
			paths[path] = map[string]any{}
		}
		paths[path][m] = op
	}

	var tags []map[string]any
	described := map[string]bool{}
	for _, t := range d.Tags {
		tags = append(tags, map[string]any{"name": t.Name, "description": t.Description})
		described[t.Name] = true
	}
	var extra []string
	for t := range tagSeen {
		if !described[t] {
			extra = append(extra, t)
		}
	}
	sort.Strings(extra)
	for _, t := range extra {
		tags = append(tags, map[string]any{"name": t})
	}

	comps := map[string]any{"schemas": schemas}
	if hasAuth {
		comps["securitySchemes"] = map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer"}}
	}
	doc := map[string]any{"openapi": OpenAPIVersion, "info": info, "servers": servers, "paths": paths, "components": comps}
	if len(tags) > 0 {
		doc["tags"] = tags
	}
	return doc
}

func str() map[string]any { return map[string]any{"type": "string"} }

var pathParam = regexp.MustCompile(`\{([^}]+?)(\.\.\.)?\}`)

func openAPIPath(p string) string { return pathParam.ReplaceAllString(p, "{$1}") }

var nonIdent = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

func schemaName(n string) string { return nonIdent.ReplaceAllString(n, "_") }

func uniqueOpID(e EndpointDoc, used map[string]int) string {
	id := e.Name
	if id == "" {
		id = strings.ToLower(e.Method) + "_" + strings.Trim(nonIdent.ReplaceAllString(e.Path, "_"), "_")
	}
	id = nonIdent.ReplaceAllString(id, "_")
	used[id]++
	if n := used[id]; n > 1 {
		id += "_" + strconv.Itoa(n)
	}
	return id
}

func scopesOf(a *AuthSpec) []string {
	s := append([]string{}, a.Scopes...)
	return append(s, a.ScopesAny...)
}

func streamNote(s *StreamDoc) string {
	if s.Kind == "sse" {
		return "Server-Sent Events stream (text/event-stream); each event's data is a JSON `" + s.Event + "`."
	}
	return "WebSocket endpoint: connect with an HTTP upgrade. Server sends `" + s.Send + "`, client sends `" + s.Receive + "`."
}

// paramsFor lists path, query, header and cookie parameters.
func paramsFor(e EndpointDoc, d *Descriptor) []map[string]any {
	var out []map[string]any
	for _, p := range e.Params {
		in := p.In
		if in != "path" && in != "query" && in != "header" && in != "cookie" {
			continue
		}
		prm := map[string]any{"name": p.Name, "in": in, "schema": fieldSchema(p, d)}
		if in == "path" || p.Required {
			prm["required"] = true
		}
		if p.Doc != "" {
			prm["description"] = p.Doc
		}
		if p.Example != "" {
			prm["example"] = exampleValue(p.Type, p.Example)
		}
		out = append(out, prm)
	}
	return out
}

func bodySchema(b *BodyDoc, d *Descriptor) map[string]any {
	if _, ok := d.Types[b.Type]; ok {
		return map[string]any{"$ref": "#/components/schemas/" + schemaName(b.Type)}
	}
	if len(b.Fields) > 0 {
		return objectSchema("", b.Fields, d)
	}
	return typeSchema(b.Type, d)
}

func responsesFor(e EndpointDoc, d *Descriptor) map[string]any {
	out := map[string]any{}
	for _, r := range e.Responses {
		code := strconv.Itoa(r.Status)
		resp := map[string]any{"description": orDefault(r.Description, statusText(r.Status))}
		switch {
		case r.Status < 200 || r.Status == 204 || r.Status == 304:
			// no body: 101 Switching Protocols (WebSocket), or a status that cannot carry one
		case r.Status >= 400 && r.ContentType == "":
			resp["content"] = map[string]any{jsonMediaType: map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Failure"}}}
		case r.ContentType == "" || r.ContentType == jsonMediaType:
			// A JSON body is the data of the envelope.
			data := map[string]any{"nullable": true}
			if r.Type != "" {
				data = typeSchema(r.Type, d)
			}
			env := map[string]any{"schema": map[string]any{"allOf": []any{
				map[string]any{"$ref": "#/components/schemas/Envelope"},
				map[string]any{"type": "object", "properties": map[string]any{"data": data}},
			}}}
			content := map[string]any{jsonMediaType: env}
			for _, f := range r.Formats {
				content[f] = env
			}
			resp["content"] = content
		case r.Type != "":
			resp["content"] = map[string]any{r.ContentType: map[string]any{"schema": typeSchema(r.Type, d)}}
		default:
			resp["content"] = map[string]any{r.ContentType: map[string]any{}}
		}
		out[code] = resp
	}
	// Documented error codes, grouped by status.
	byStatus := map[int][]string{}
	for _, c := range e.Errors {
		for _, ed := range d.Errors {
			if ed.Code == c {
				byStatus[ed.Status] = append(byStatus[ed.Status], c)
			}
		}
	}
	for st, codes := range byStatus {
		key := strconv.Itoa(st)
		if _, taken := out[key]; taken {
			continue
		}
		sort.Strings(codes)
		out[key] = map[string]any{"description": "Error codes: " + strings.Join(codes, ", "),
			"content": map[string]any{jsonMediaType: map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Failure"}}}}
	}
	if len(out) == 0 {
		out["default"] = map[string]any{"description": "response"}
	}
	return out
}

func statusText(code int) string {
	if code >= 400 {
		return "error"
	}
	return "success"
}

func objectSchema(doc string, fields []FieldDoc, d *Descriptor) map[string]any {
	props := map[string]any{}
	var required []string
	for _, f := range fields {
		props[f.Name] = fieldSchema(f, d)
		if f.Required {
			required = append(required, f.Name)
		}
	}
	s := map[string]any{"type": "object", "properties": props}
	if doc != "" {
		s["description"] = doc
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func fieldSchema(f FieldDoc, d *Descriptor) map[string]any {
	s := typeSchema(f.Type, d)
	if _, isRef := s["$ref"]; isRef {
		if f.Nullable || f.Doc != "" {
			s = map[string]any{"allOf": []any{s}} // a $ref cannot carry siblings in 3.0
		} else {
			return s
		}
	}
	if f.Nullable {
		s["nullable"] = true
	}
	if f.Doc != "" {
		s["description"] = f.Doc
	}
	if len(f.Enum) > 0 {
		s["enum"] = f.Enum
	}
	if f.Default != "" {
		s["default"] = exampleValue(f.Type, f.Default)
	}
	if f.Example != "" {
		s["example"] = exampleValue(f.Type, f.Example)
	}
	return s
}

// exampleValue parses a textual example into the JSON type the schema declares.
func exampleValue(typ, v string) any {
	switch {
	case typ == "bool":
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	case strings.HasPrefix(typ, "int"), strings.HasPrefix(typ, "uint"):
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	case strings.HasPrefix(typ, "float"):
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n
		}
	}
	return v
}

// typeSchema maps a descriptor type expression ("[]User", "map[string]int",
// "time", ...) to a JSON Schema.
func typeSchema(t string, d *Descriptor) map[string]any {
	switch {
	case strings.HasPrefix(t, "[]"):
		return map[string]any{"type": "array", "items": typeSchema(t[2:], d)}
	case strings.HasPrefix(t, "map["):
		if i := strings.Index(t, "]"); i > 0 {
			return map[string]any{"type": "object", "additionalProperties": typeSchema(t[i+1:], d)}
		}
	}
	switch t {
	case "string":
		return str()
	case "bool":
		return map[string]any{"type": "boolean"}
	case "time":
		return map[string]any{"type": "string", "format": "date-time"}
	case "duration":
		return map[string]any{"type": "string", "description": "duration, e.g. 1h30m"}
	case "bytes":
		return map[string]any{"type": "string", "format": "byte"}
	case "any":
		return map[string]any{}
	case "float32", "float64":
		return map[string]any{"type": "number"}
	}
	if strings.HasPrefix(t, "int") || strings.HasPrefix(t, "uint") {
		s := map[string]any{"type": "integer"}
		switch t {
		case "int64", "uint64":
			s["format"] = "int64"
		case "int32", "uint32":
			s["format"] = "int32"
		}
		return s
	}
	if _, ok := d.Types[t]; ok {
		return map[string]any{"$ref": "#/components/schemas/" + schemaName(t)}
	}
	return map[string]any{"description": fmt.Sprintf("Go type %s", t)}
}
