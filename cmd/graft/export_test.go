package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToOpenAPI31(t *testing.T) {
	in := `{"openapi":"3.0.3","info":{"title":"x","version":"1"},"paths":{},
	 "components":{"schemas":{
	  "A":{"type":"string","nullable":true},
	  "B":{"nullable":true,"$ref":"#/components/schemas/A","description":"kept here"},
	  "C":{"type":"integer","minimum":1,"exclusiveMinimum":true,"maximum":9,"exclusiveMaximum":false},
	  "D":{"type":"object","properties":{"nullable":{"type":"boolean","nullable":false},"inner":{"type":"array","items":{"type":"number","nullable":true}}}},
	  "E":{"nullable":true}
	 }}}`
	out, err := toOpenAPI31([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI    string `json:"openapi"`
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Components.Schemas
	got := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	checks := map[string]string{
		"openapi":  doc.OpenAPI,
		"A":        got(s["A"]),
		"B":        got(s["B"]),
		"C":        got(s["C"]),
		"D.nested": got(s["D"]["properties"]),
		"E":        got(s["E"]),
	}
	want := map[string]string{
		"openapi":  "3.1.0",
		"A":        `{"type":["string","null"]}`,
		"B":        `{"anyOf":[{"$ref":"#/components/schemas/A"},{"type":"null"}],"description":"kept here"}`,
		"C":        `{"exclusiveMinimum":1,"maximum":9,"type":"integer"}`,
		"D.nested": `{"inner":{"items":{"type":["number","null"]},"type":"array"},"nullable":{"type":"boolean"}}`,
		"E":        `{}`,
	}
	for k, w := range want {
		if checks[k] != w {
			t.Errorf("%s: got %s, want %s", k, checks[k], w)
		}
	}
	if strings.Contains(string(out), `"nullable":true`) {
		t.Errorf("nullable left: %s", out)
	}
	if _, err := toOpenAPI31([]byte(`{"openapi":"3.1.0"}`)); err == nil {
		t.Error("a 3.1 document is not converted again")
	}
	if _, err := toOpenAPI31([]byte(`not json`)); err == nil {
		t.Error("garbage accepted")
	}
}

func TestSameJSONIgnoresFormatting(t *testing.T) {
	same, err := sameJSON([]byte(`{"a":1,"b":[1,2]}`), []byte("{\n  \"b\": [1, 2],\n  \"a\": 1\n}\n"))
	if err != nil || !same {
		t.Fatalf("%v %v", same, err)
	}
	if same, _ := sameJSON([]byte(`{"a":1}`), []byte(`{"a":2}`)); same {
		t.Fatal("different content")
	}
	if _, err := sameJSON([]byte(`{`), []byte(`{}`)); err == nil {
		t.Fatal("invalid JSON")
	}
}

// Against a real application: export, then --check passes on the file and
// fails once it is stale.
func TestExportOpenAPIAndCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an application")
	}
	app := "../../bench/minimal"
	file := filepath.Join(t.TempDir(), "openapi.json")
	if _, err := stdio(t, "", func() error { return cmdExport([]string{"openapi", app, "--out", file}) }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	if !strings.Contains(string(b), `"/hello"`) || !strings.Contains(string(b), `"openapi": "3.0.3"`) {
		t.Fatalf("%s", b)
	}
	if out, err := stdio(t, "", func() error { return cmdExport([]string{"openapi", app, "--out", file, "--check"}) }); err != nil || !strings.Contains(out, "is current") {
		t.Fatalf("a fresh file: %v %s", err, out)
	}
	_ = os.WriteFile(file, []byte(strings.Replace(string(b), `"/hello"`, `"/goodbye"`, 1)), 0o644)
	_, err := stdio(t, "", func() error { return cmdExport([]string{"openapi", app, "--out", file, "--check"}) })
	var code exitError
	if !errors.As(err, &code) || code != 1 {
		t.Fatalf("a stale file fails the check: %v", err)
	}
	if out, err := stdio(t, "", func() error { return cmdExport([]string{"openapi", app, "--version", "3.1", "--out", "-"}) }); err != nil || !strings.Contains(out, `"3.1.0"`) {
		t.Fatalf("3.1 to stdout: %v", err)
	}
	dir := t.TempDir()
	if _, err := stdio(t, "", func() error { return docsBuild([]string{app, "--out", dir}) }); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"graft.api.json", "index.html", "openapi.json"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("docs build: %s missing", f)
		}
	}
	for _, bad := range [][]string{nil, {"swagger"}, {"openapi", "--version", "2.0"}, {"openapi", "a", "b"}} {
		if err := cmdExport(bad); err == nil {
			t.Errorf("export %v accepted", bad)
		}
	}
}
