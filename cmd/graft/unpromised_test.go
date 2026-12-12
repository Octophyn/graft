package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The embedded table matches the doc comments of the v1 modules. When this
// fails, run make api-update and review the diff of cmd/graft/unpromised.txt.
func TestUnpromisedTableIsCurrent(t *testing.T) {
	var all []unpromised
	for _, m := range v1Modules {
		us, err := scanUnpromised(filepath.Join("..", "..", m))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, us...)
	}
	if got := formatUnpromised(all); got != unpromisedTable {
		t.Fatal("cmd/graft/unpromised.txt is stale: run make api-update and review the diff")
	}
	if len(all) == 0 {
		t.Fatal("no unpromised declarations found: the scan is broken")
	}
}

func TestV1ModulesAgreeWithMakefile(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if name, val, ok := strings.Cut(line, ":="); ok && strings.TrimSpace(name) == "V1" {
			val, _, _ = strings.Cut(val, "#")
			if got, want := strings.Join(strings.Fields(val), " "), strings.Join(v1Modules, " "); got != want {
				t.Fatalf("Makefile V1 is %q, v1Modules is %q", got, want)
			}
			return
		}
	}
	t.Fatal("no V1 := line in the Makefile")
}

// A method marked on its own must not also be in the baseline (the top-level
// names are checked by TestUpgradeRulesAgreeWithTheAPIBaselines).
func TestUnpromisedMethodsAreNotInTheBaselines(t *testing.T) {
	var base strings.Builder
	for _, f := range []string{"core", "web", "db", "actuator", "security", "test"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "api", f+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		base.Write(data)
	}
	for _, u := range parseUnpromised(unpromisedTable) {
		typ, meth, ok := strings.Cut(u.Name, ".")
		if !ok {
			continue
		}
		for _, recv := range []string{"(" + typ + ") ", "(*" + typ + ") "} {
			if strings.Contains(base.String(), "method "+recv+meth+"(") {
				t.Errorf("%s %s is marked %s but is in the API baseline", u.Pkg, u.Name, u.Kind)
			}
		}
	}
}

func TestScanUnpromised(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/m\n",
		"a.go": `package m

// Widget is new.
//
// Experimental: the shape
// may change.
type Widget struct{}

// Name is promised on its own type.
func (Widget) Name() string { return "" }

// Plain is promised.
type Plain struct{}

// Odd is not.
//
// Experimental: see Plain.Odd.
func (Plain) Odd() {}

// NewWidget makes one.
//
// Experimental: see Widget.
func NewWidget() Widget { return Widget{} }

// Helper is for generated code.
//
// Internal: emitted by a tool.
func Helper() {}

// Codes are not settled.
//
// Experimental: see Widget.
const (
	A = 1
	B = 2
)

// Unknown points nowhere.
//
// Experimental: see Nothing.
var Unknown int
`,
		"sub/doc.go":      "// Package sub is new.\n//\n// Experimental: all of it.\npackage sub\n\n// X is covered by the package.\nfunc X() {}\n",
		"internal/i/i.go": "package i\n\n// Y is internal by location.\n//\n// Experimental: never listed.\nfunc Y() {}\n",
	})
	us, err := scanUnpromised(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]unpromised{}
	for _, u := range us {
		got[u.Pkg+" "+u.Name] = u
	}
	want := map[string]string{
		"example.com/m Widget":    "experimental|the shape may change.",
		"example.com/m NewWidget": "experimental|like Widget: the shape may change.",
		"example.com/m A":         "experimental|like Widget: the shape may change.",
		"example.com/m B":         "experimental|like Widget: the shape may change.",
		"example.com/m Plain.Odd": "experimental|see Plain.Odd.", // a self-reference stays as written
		"example.com/m Helper":    "internal|emitted by a tool.",
		"example.com/m Unknown":   "experimental|see Nothing.",
		"example.com/m/sub *":     "experimental|all of it.",
	}
	for k, w := range want {
		u, ok := got[k]
		if !ok {
			t.Errorf("missing %s", k)
			continue
		}
		if g := u.Kind + "|" + u.Reason; g != w {
			t.Errorf("%s: %q, want %q", k, g, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d entries, want %d: %+v", len(got), len(want), us)
	}

	// The snapshot leaves out exactly what the inventory lists.
	snap, err := apiSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Widget", "NewWidget", "Helper", "Odd", "A ", "B ", "Unknown", "/sub"} {
		if strings.Contains(snap, name) {
			t.Errorf("snapshot lists %q, which the inventory says is unpromised:\n%s", name, snap)
		}
	}
	if !strings.Contains(snap, "type Plain struct") {
		t.Errorf("snapshot lost a promised type:\n%s", snap)
	}
}

func TestUpgradeWarnsAboutEveryUnpromisedName(t *testing.T) {
	withTestRules(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/app\n",
		"a.go": `package app

import (
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

var _ = security.NewMagicLink
var _ = security.NewSessions // graduated in phase 3: promised, no finding
var _ web.Route
var _ = web.SSE[int, int] // graduated in phase 5: promised, no finding
var _ = web.NewServer
var _ = web.Found       // graduated in phase 1: promised, no finding
var _ web.OffsetQuery   // likewise
var _ = web.RegisterProblemMapper // removed: reported as removed, not as unpromised
`})
	fs, err := upgrade([]string{dir}, false)
	if err != nil {
		t.Fatal(err)
	}
	exp := byRule(fs, "experimental")
	if len(exp) != 3 {
		t.Fatalf("experimental: %d, want 3: %+v", len(exp), fs)
	}
	for _, f := range exp {
		if f.Severity != sevWarning || !strings.Contains(f.Message, "not part of the v1 promise: ") {
			t.Errorf("finding: %+v", f)
		}
	}
	if !strings.Contains(exp[0].Message, "security.NewMagicLink is Experimental") || !strings.Contains(exp[0].Message, "the magic link is a Flow") {
		t.Errorf("message does not carry the reason: %q", exp[0].Message)
	}
	if n := len(byRule(fs, "removed")); n != 1 {
		t.Errorf("removed: %d, want 1: %+v", n, fs)
	}
	for _, f := range fs {
		if strings.Contains(f.Message, "web.Found") || strings.Contains(f.Message, "web.OffsetQuery") || strings.Contains(f.Message, "security.NewSessions") || strings.Contains(f.Message, "web.SSE") {
			t.Errorf("a promised API was flagged: %+v", f)
		}
	}
}

// Every module of the workspace is either one of the v1 modules or listed as
// pre-1.0, so graft upgrade never mistakes an unpromised module for a promised
// one. The sample, benchmark and integration modules are not published.
func TestEveryModuleIsV1OrPreV1(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "go.work"))
	if err != nil {
		t.Fatal(err)
	}
	v1 := map[string]bool{}
	for _, m := range v1Modules {
		v1[strings.TrimPrefix(m, ".")] = true
	}
	for _, line := range strings.Split(string(data), "\n") {
		dir := strings.TrimSpace(line)
		if !strings.HasPrefix(dir, "./") && dir != "." {
			continue
		}
		dir = strings.TrimPrefix(strings.TrimPrefix(dir, "."), "/")
		switch dir {
		case "e2e", "bench", "integration":
			continue
		}
		if v1[dir] {
			continue
		}
		path := graftPath + "/" + dir
		listed := false
		for prefix := range preV1 {
			listed = listed || path == prefix || strings.HasPrefix(path, prefix+"/")
		}
		if !listed {
			t.Errorf("module %s is neither a v1 module nor in preV1 (cmd/graft/upgrade.go) and DevDocs/reference/stability.md", dir)
		}
	}
}
