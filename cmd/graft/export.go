package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/Octophyn/graft"
)

// docArtifacts runs the application in tool mode (GRAFT_BUILD_DOCS) and returns
// the documentation it produces: graft.api.json, index.html and, when
// server.docs.collection is on (the default), openapi.json. The OpenAPI document
// is the one the application serves for download, so an export never differs
// from what the running service describes.
func docArtifacts(pkg, profile string) (map[string][]byte, error) {
	tmp, err := os.MkdirTemp("", "graft-docs-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	env := []string{graft.EnvBuildDocs + "=" + tmp}
	if profile != "" {
		env = append(env, "GRAFT_PROFILE="+profile)
	}
	if os.Getenv("GRAFT_LOG_LEVEL") == "" {
		env = append(env, "GRAFT_LOG_LEVEL=error")
	}
	if err := runApp(pkg, env...); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(tmp, e.Name()))
		if err != nil {
			return nil, err
		}
		out[e.Name()] = b
	}
	return out, nil
}

// docProfile is the profile documentation is built with: the endpoints are the
// same in every profile, and dev builds without production secrets.
func docProfile(flags map[string]string) string {
	if p := flags["profile"]; p != "" {
		return p
	}
	return "dev"
}

const docsBuildUsage = `graft docs build [pkg] [--out docs] [--profile dev]
  Write the API documentation as files: graft.api.json (the descriptor),
  index.html (a self-contained docs site, no server needed) and openapi.json
  (when server.docs.collection is on). Built from the application itself.`

func docsBuild(args []string) error {
	pos, flags, err := parseArgs(args, "out", "profile")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", docsBuildUsage)
	}
	pkg := "."
	if len(pos) == 1 {
		pkg = pos[0]
	}
	arts, err := docArtifacts(pkg, docProfile(flags))
	if err != nil {
		return err
	}
	if len(arts) == 0 {
		return fmt.Errorf("the application produced no documentation (is web.Module installed?)")
	}
	dir := valueOr(flags["out"], "docs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(arts))
	for n := range arts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), arts[n], 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s\n", filepath.Join(dir, n))
	}
	return nil
}

const exportUsage = `graft export openapi [pkg] [--out openapi.json] [--version 3.0|3.1] [--profile dev] [--check]
  Write the application's OpenAPI document: the one its docs offer for download,
  built from the same endpoint declarations. --version 3.1 converts it to
  OpenAPI 3.1 (JSON Schema 2020-12 nullability); 3.0 (the default) is what most
  gateways and generators accept. --out - writes to standard output. --check
  writes nothing and exits 1 when the file differs from what the code describes
  (a CI freshness check). --profile prod gives production server URLs.`

const exportAsyncUsage = `graft export asyncapi [pkg] [--out asyncapi.json] [--profile dev] [--check]
  Write the AsyncAPI 3.0 document of the application's topics: a channel per
  topic with its message schema and the Graft envelope headers, a receive
  operation per consumer group. --out - writes to standard output; --check
  exits 1 when the file differs from what the code describes.`

func cmdExport(args []string) error {
	if len(args) > 0 && args[0] == "asyncapi" {
		return exportAsyncAPI(args[1:])
	}
	if len(args) == 0 || args[0] != "openapi" {
		return fmt.Errorf("usage: %s\n%s", exportUsage, exportAsyncUsage)
	}
	check := hasBool(args[1:], "check")
	pos, flags, err := parseArgs(stripBool(args[1:], "check"), "out", "version", "profile")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", exportUsage)
	}
	version := valueOr(flags["version"], "3.0")
	if version != "3.0" && version != "3.1" {
		return fmt.Errorf("--version is 3.0 or 3.1")
	}
	pkg := "."
	if len(pos) == 1 {
		pkg = pos[0]
	}
	arts, err := docArtifacts(pkg, docProfile(flags))
	if err != nil {
		return err
	}
	raw, ok := arts["openapi.json"]
	if !ok {
		return fmt.Errorf("the application produced no OpenAPI document: is web.Module installed, and server.docs.collection on (the default)?")
	}
	doc := raw
	if version == "3.1" {
		if doc, err = toOpenAPI31(raw); err != nil {
			return err
		}
	}
	out := valueOr(flags["out"], "openapi.json")
	if check {
		existing, err := os.ReadFile(out)
		if err != nil {
			return fmt.Errorf("%s: %w (run graft export openapi to create it)", out, err)
		}
		same, err := sameJSON(existing, doc)
		if err != nil {
			return fmt.Errorf("%s: %w", out, err)
		}
		if !same {
			fmt.Fprintf(os.Stderr, "%s is stale: the API changed; run graft export openapi --version %s --out %s\n", out, version, out)
			return exitError(1)
		}
		fmt.Printf("%s is current\n", out)
		return nil
	}
	if out == "-" {
		_, err := os.Stdout.Write(doc)
		return err
	}
	if err := os.WriteFile(out, doc, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s (OpenAPI %s)\n", out, version)
	return nil
}

// sameJSON compares two JSON documents by content, not formatting.
func sameJSON(a, b []byte) (bool, error) {
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return false, err
	}
	return reflect.DeepEqual(x, y), nil
}

// toOpenAPI31 converts an OpenAPI 3.0 document to 3.1. The schemas are JSON
// Schema 2020-12 in 3.1: "nullable" is gone, and a nullable schema lists
// "null" among its types (or, without a type, is any-of itself and null);
// exclusiveMinimum and exclusiveMaximum are numbers instead of flags. The
// rest of the document is the same in both versions.
func toOpenAPI31(raw []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("the application's OpenAPI document does not parse: %w", err)
	}
	if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.0") {
		return nil, fmt.Errorf("expected an OpenAPI 3.0 document, got %q", v)
	}
	doc["openapi"] = "3.1.0"
	convertSchemas(doc)
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func convertSchemas(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			t[k] = convertSchemas(child)
		}
		for _, bound := range []struct{ flag, limit string }{{"exclusiveMinimum", "minimum"}, {"exclusiveMaximum", "maximum"}} {
			if on, ok := t[bound.flag].(bool); ok {
				delete(t, bound.flag)
				if lim, has := t[bound.limit]; has && on {
					t[bound.flag] = lim
					delete(t, bound.limit)
				}
			}
		}
		if nullable, ok := t["nullable"].(bool); ok {
			delete(t, "nullable")
			if nullable {
				switch typ := t["type"].(type) {
				case string:
					t["type"] = []any{typ, "null"}
				case nil:
					inner := map[string]any{}
					for k, val := range t {
						if k != "description" {
							inner[k] = val
							delete(t, k)
						}
					}
					if len(inner) == 0 {
						break // a schema that allows anything already allows null
					}
					t["anyOf"] = []any{inner, map[string]any{"type": "null"}}
				}
			}
		}
		return t
	case []any:
		for i, child := range t {
			t[i] = convertSchemas(child)
		}
	}
	return v
}

func exportAsyncAPI(args []string) error {
	check := hasBool(args, "check")
	pos, flags, err := parseArgs(stripBool(args, "check"), "out", "profile")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", exportAsyncUsage)
	}
	pkg := "."
	if len(pos) == 1 {
		pkg = pos[0]
	}
	arts, err := docArtifacts(pkg, docProfile(flags))
	if err != nil {
		return err
	}
	doc, ok := arts["asyncapi.json"]
	if !ok {
		return fmt.Errorf("the application has no topics to describe (declare them with messaging.NewTopic; is web.Module installed?)")
	}
	out := valueOr(flags["out"], "asyncapi.json")
	if check {
		existing, err := os.ReadFile(out)
		if err != nil {
			return fmt.Errorf("%s: %w (run graft export asyncapi to create it)", out, err)
		}
		same, err := sameJSON(existing, doc)
		if err != nil {
			return fmt.Errorf("%s: %w", out, err)
		}
		if !same {
			fmt.Fprintf(os.Stderr, "%s is stale: the topics changed; run graft export asyncapi --out %s\n", out, out)
			return exitError(1)
		}
		fmt.Printf("%s is current\n", out)
		return nil
	}
	if out == "-" {
		_, err := os.Stdout.Write(doc)
		return err
	}
	if err := os.WriteFile(out, doc, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s (AsyncAPI 3.0)\n", out)
	return nil
}
