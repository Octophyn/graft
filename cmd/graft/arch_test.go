package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// archModule writes a small module: two features, three layers, a domain
// package and a command, with one violation of each rule kind.
func archModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/shop\n\ngo 1.27\n",
		"internal/features/orders/http/h.go": `package http

import (
	_ "example.com/shop/internal/features/billing/api"
	_ "example.com/shop/internal/features/billing/store"
	_ "example.com/shop/internal/features/orders/model"
)
`,
		"internal/features/orders/model/m.go":  "package model\n",
		"internal/features/billing/api/a.go":   "package api\n",
		"internal/features/billing/store/s.go": "package store\n",
		"internal/handlers/h.go":               "package handlers\n\nimport _ \"example.com/shop/internal/service\"\n",
		"internal/service/s.go":                "package service\n\nimport (\n\t_ \"example.com/shop/internal/store\"\n\t_ \"example.com/shop/internal/handlers/util\"\n)\n",
		"internal/handlers/util/u.go":          "package util\n",
		"internal/store/s.go":                  "package store\n\nimport _ \"database/sql\"\n",
		"internal/domain/d.go":                 "package domain\n\nimport (\n\t_ \"fmt\"\n\t_ \"database/sql\"\n)\n",
		"internal/domain/d_test.go":            "package domain\n\nimport _ \"example.com/shop/internal/store\"\n",
		"cmd/app/main.go":                      "package main\n\nimport (\n\t_ \"os\"\n\t_ \"example.com/shop/internal/service\"\n\t_ \"example.com/shop/internal/store\"\n)\n\nfunc main() {}\n",
	}
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const archRulesYAML = `rules:
  - name: features
    features: internal/features/{feature}/...
    public: [api]
  - name: layers
    layers:
      - handlers: internal/handlers/...
      - services: internal/service/...
      - store: internal/store/...
  - name: pure domain
    from: internal/domain/...
    deny: [database/sql, ./internal/store/...]
    tests: true
  - name: thin commands
    from: cmd/...
    allow: [std, internal/service/...]
    severity: warning
  - name: stale
    from: internal/nothing/...
    deny: [std]
`

func TestArchCheck(t *testing.T) {
	dir := archModule(t)
	g, err := loadArchGraph(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, archFile), []byte(archRulesYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	rules, err := loadArchRules(g, filepath.Join(dir, archFile))
	if err != nil {
		t.Fatal(err)
	}
	vs, warnings := checkArch(g, rules)
	want := []struct{ rule, pkg, imp, file, msg string }{
		{"features", "internal/features/orders/http", "internal/features/billing/store", "internal/features/orders/http/h.go:5", "feature orders may only use billing through internal/features/billing/api"},
		{"layers", "internal/service", "internal/handlers/util", "internal/service/s.go:5", "layer services may not import the layer above it, handlers"},
		{"pure domain", "internal/domain", "database/sql", "internal/domain/d.go:5", "may not import database/sql"},
		{"pure domain", "internal/domain", "internal/store", "internal/domain/d_test.go:3", "may not import internal/store"},
		{"thin commands", "cmd/app", "internal/store", "cmd/app/main.go:6", "may only import std, internal/service/..."},
	}
	for _, w := range want {
		found := false
		for _, v := range vs {
			if v.Rule == w.rule && v.Package == w.pkg && v.Import == w.imp && strings.Contains(v.Message, w.msg) &&
				filepath.ToSlash(v.File)+":"+itoaArch(v.Line) == w.file {
				found = true
			}
		}
		if !found {
			t.Errorf("missing %+v", w)
		}
	}
	if len(vs) != len(want) {
		for _, v := range vs {
			t.Logf("%+v", v)
		}
		t.Errorf("%d violations, want %d (billing/api, std imports, the same feature and downward layers are allowed)", len(vs), len(want))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "internal/nothing/... matches no package") {
		t.Errorf("warnings: %v", warnings)
	}
}

func itoaArch(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestArchRulesAreValidatedStrictly(t *testing.T) {
	dir := archModule(t)
	g, err := loadArchGraph(dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ yaml, want string }{
		"typo":          {"rules:\n  - name: a\n    from: cmd/...\n    denny: [std]\n", "denny"},
		"no kind":       {"rules:\n  - name: a\n    from: cmd/...\n", "exactly one of"},
		"two kinds":     {"rules:\n  - name: a\n    from: cmd/...\n    deny: [std]\n    allow: [std]\n", "exactly one of"},
		"no name":       {"rules:\n  - deny: [std]\n    from: cmd/...\n", "needs a name"},
		"duplicate":     {"rules:\n  - name: a\n    from: x/...\n    deny: [std]\n  - name: a\n    from: y/...\n    deny: [std]\n", "two rules"},
		"no capture":    {"rules:\n  - name: a\n    features: internal/features/...\n", "{name}"},
		"bad dots":      {"rules:\n  - name: a\n    from: a/.../b\n    deny: [std]\n", "may only end"},
		"severity":      {"rules:\n  - name: a\n    from: cmd/...\n    deny: [std]\n    severity: fatal\n", "error or warning"},
		"one layer":     {"rules:\n  - name: a\n    layers:\n      - a: x/...\n", "two layers"},
		"from on layer": {"rules:\n  - name: a\n    from: x\n    layers:\n      - a: x/...\n      - b: y/...\n", "from and except"},
		"empty":         {"rules: []\n", "no rules"},
	} {
		p := filepath.Join(dir, name+".yaml")
		_ = os.WriteFile(p, []byte(c.yaml), 0o644)
		if _, err := loadArchRules(g, p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		} else if !strings.Contains(err.Error(), ".yaml:") {
			t.Errorf("%s: the error names the file and line: %v", name, err)
		}
	}
}

// The command: exit status, the baseline round trip, JSON, init and graph.
func TestArchCommands(t *testing.T) {
	dir := archModule(t)
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := stdio(t, "", func() error { return archCheckCmd(nil) }); err == nil || !strings.Contains(err.Error(), "graft arch init") {
		t.Fatalf("no rules file: %v", err)
	}
	out, err := stdio(t, "", func() error { return archInitCmd(nil) })
	if err != nil || !strings.Contains(out, "wrote graft.arch.yaml") {
		t.Fatalf("init: %v %s", err, out)
	}
	starter, _ := os.ReadFile(archFile)
	for _, want := range []string{"features: internal/features/{feature}/...", "handlers: internal/handlers/...", "services: internal/service/...", "store: internal/store/...", "from: cmd/..."} {
		if !strings.Contains(string(starter), want) {
			t.Errorf("starter lacks %q:\n%s", want, starter)
		}
	}
	if _, err := stdio(t, "", func() error { return archInitCmd(nil) }); err == nil {
		t.Fatal("init never overwrites")
	}
	// The starter's rules run, and find the module's violations.
	if out, err := stdio(t, "", func() error { return archCheckCmd(nil) }); err == nil || !strings.Contains(out, "billing/store") {
		t.Fatalf("starter rules: %v\n%s", err, out)
	}

	_ = os.WriteFile(archFile, []byte(archRulesYAML), 0o644)
	out, err = stdio(t, "", func() error { return archCheckCmd(nil) })
	if err == nil || !strings.Contains(out, "internal/features/orders/http/h.go:5: internal/features/orders/http imports internal/features/billing/store") ||
		!strings.Contains(out, "5 violation(s)") || !strings.Contains(out, "warning: rule \"stale\"") {
		t.Fatalf("check: %v\n%s", err, out)
	}
	// Accept today's violations: only new ones fail from now on.
	if out, err := stdio(t, "", func() error { return archCheckCmd([]string{"--update-baseline"}) }); err != nil || !strings.Contains(out, "5 violation(s) accepted") {
		t.Fatalf("baseline: %v %s", err, out)
	}
	if out, err := stdio(t, "", func() error { return archCheckCmd(nil) }); err != nil || !strings.Contains(out, "0 violation(s), 5 baselined") {
		t.Fatalf("baselined: %v\n%s", err, out)
	}
	_ = os.WriteFile("internal/store/s.go", []byte("package store\n\nimport _ \"example.com/shop/internal/service\"\n"), 0o644) // a new upward import
	out, err = stdio(t, "", func() error { return archCheckCmd([]string{"--json"}) })
	var res struct {
		Violations []ArchViolation `json:"violations"`
	}
	if jerr := json.Unmarshal([]byte(out), &res); err == nil || jerr != nil {
		t.Fatalf("a new violation fails: %v %v\n%s", err, jerr, out)
	}
	newOnes := 0
	for _, v := range res.Violations {
		if !v.Baselined {
			newOnes++
			if v.Package != "internal/store" || v.Rule != "layers" {
				t.Errorf("new: %+v", v)
			}
		}
	}
	if newOnes != 1 {
		t.Fatalf("one new violation: %+v", res.Violations)
	}
	// Fixing a baselined one is reported.
	_ = os.WriteFile("internal/domain/d.go", []byte("package domain\n"), 0o644)
	_ = os.WriteFile("internal/store/s.go", []byte("package store\n"), 0o644)
	if out, err := stdio(t, "", func() error { return archCheckCmd(nil) }); err != nil || !strings.Contains(out, "1 baselined violation(s) are fixed") {
		t.Fatalf("fixed: %v\n%s", err, out)
	}

	// graft check runs the rules when the file exists.
	skip := []string{"--skip", "fmt,vet,lint,generate,test,vuln,doctor,upgrade"}
	if out, err := stdio(t, "", func() error { return cmdCheck(skip) }); err != nil || !strings.Contains(out, "==> arch") {
		t.Fatalf("graft check runs arch: %v\n%s", err, out)
	}
	_ = os.WriteFile("internal/store/s.go", []byte("package store\n\nimport _ \"example.com/shop/internal/handlers\"\n"), 0o644)
	if out, err := stdio(t, "", func() error { return cmdCheck(skip) }); err == nil || !strings.Contains(out, "arch") {
		t.Fatalf("graft check fails on a violation: %v\n%s", err, out)
	}
	_ = os.WriteFile("internal/store/s.go", []byte("package store\n"), 0o644)

	out, err = stdio(t, "", func() error { return archGraphCmd([]string{"--depth", "2"}) })
	if err != nil || !strings.HasPrefix(out, "graph LR\n") || !strings.Contains(out, `["internal/features"]`) || !strings.Contains(out, " --> ") {
		t.Fatalf("mermaid: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return archGraphCmd([]string{"--format", "dot"}) }); err != nil || !strings.Contains(out, "digraph \"example.com/shop\"") || !strings.Contains(out, "->") {
		t.Fatalf("dot: %v\n%s", err, out)
	}
	for _, bad := range [][]string{nil, {"nope"}, {"graph", "--format", "svg"}, {"graph", "--depth", "0"}, {"check", "extra"}} {
		if _, err := stdio(t, "", func() error { return cmdArch(bad) }); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
