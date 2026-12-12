package main

import (
	"bytes"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func byRule(fs []upFinding, rule string) []upFinding {
	var out []upFinding
	for _, f := range fs {
		if f.Rule == rule {
			out = append(out, f)
		}
	}
	return out
}

// The rule table ships empty until a release changes something, so the tests
// install rules of each kind. They describe changes as a release would: renames
// (fixable), a call whose shape changed (fixable) and a removal (reported).
var testRules = []upRule{
	{pkg: graftPath, name: "String", id: "renamed", severity: sevError, to: "StringAttr", msg: "graft.String is now graft.StringAttr"},
	{pkg: graftPath, name: "Int", id: "renamed", severity: sevError, to: "IntAttr", msg: "graft.Int is now graft.IntAttr"},
	{pkg: graftPath, name: "Bool", id: "renamed", severity: sevError, to: "BoolAttr", msg: "graft.Bool is now graft.BoolAttr"},
	{pkg: graftPath + "/test", name: "Event", id: "renamed", severity: sevError, to: "SSEEvent", msg: "test.Event is now test.SSEEvent"},
	{pkg: graftPath + "/test", name: "ReadText", id: "reshaped", severity: sevError, msg: "test.ReadText(app, conn) is now app.ReadText(conn)", reshape: reshapeToMethod},
	{pkg: graftPath + "/actuator", name: "NewHealth", id: "removed", severity: sevError, msg: "actuator.NewHealth is no longer exported: install actuator.Module()"},
	{pkg: graftPath + "/web", name: "RegisterProblemMapper", id: "removed", severity: sevError, msg: "web.RegisterProblemMapper is now Router.UseErrorMapper"},
}

// withTestRules puts testRules in front of the real table for one test.
func withTestRules(t *testing.T) {
	t.Helper()
	saved := upgradeRules
	upgradeRules = append(append([]upRule{}, testRules...), saved...)
	t.Cleanup(func() { upgradeRules = saved })
}

// reshapeToMethod turns pkg.F(recv, arg) into recv.F(arg), parenthesising a
// receiver that is not a simple operand.
func reshapeToMethod(src []byte, call *ast.CallExpr, fset *token.FileSet) (string, bool) {
	if len(call.Args) != 2 || call.Ellipsis.IsValid() {
		return "", false
	}
	text := func(n ast.Node) string {
		return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}
	recv := text(call.Args[0])
	switch call.Args[0].(type) {
	case *ast.Ident, *ast.SelectorExpr, *ast.CallExpr, *ast.IndexExpr, *ast.ParenExpr:
	default:
		recv = "(" + recv + ")"
	}
	return recv + "." + call.Fun.(*ast.SelectorExpr).Sel.Name + "(" + text(call.Args[1]) + ")", true
}

const oldSource = `package app

import (
	"fmt"

	g "github.com/Octophyn/graft"
	"github.com/Octophyn/graft/test"
)

// graft.String in a comment, and "graft.String" in a string, are not code.
var s = "g.String"

func f(app *test.App, c *ws.Conn) {
	attrs := []g.Attr{g.String("a", "b"), g.Int("n", 1), g.Bool("ok", true)}
	var ev test.Event
	_ = ev
	fmt.Println(attrs, test.ReadText(app, c), test.ReadText(&x, c))
}

func shadow() {
	g := struct{ String func() }{}
	g.String()
}
`

func TestUpgradeFixesRenamesAndReshapedCall(t *testing.T) {
	withTestRules(t)
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/app\n\ngo 1.27\n", "app.go": oldSource})

	fs, err := upgrade([]string{dir}, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(byRule(fs, "renamed")); n != 4 { // String, Int, Bool, Event
		t.Fatalf("%d renames found, want 4: %+v", n, fs)
	}
	if n := len(byRule(fs, "reshaped")); n != 2 {
		t.Fatalf("%d reshaped calls found, want 2", n)
	}
	if read(t, dir, "app.go") != oldSource {
		t.Fatal("a check without --fix must not touch files")
	}
	for _, f := range fs {
		if f.Rule == "renamed" && !f.Fixable {
			t.Errorf("%+v should be fixable", f)
		}
		if f.Line > 0 && f.Rule == "renamed" && strings.Contains(f.Message, "String") && f.Line != 14 {
			t.Errorf("String rename reported at line %d, want 14 (the comment and string literal are not code, the shadowing variable is not the package)", f.Line)
		}
	}

	fixed, err := upgrade([]string{dir}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fixed {
		if (f.Rule == "renamed" || f.Rule == "reshaped") && !f.Fixed {
			t.Errorf("not fixed: %+v", f)
		}
	}
	got := read(t, dir, "app.go")
	for _, want := range []string{"g.StringAttr(", "g.IntAttr(", "g.BoolAttr(", "test.SSEEvent", "app.ReadText(c)", "(&x).ReadText(c)",
		`// graft.String in a comment`, `"g.String"`, "g.String()"} {
		if !strings.Contains(got, want) {
			t.Errorf("fixed source lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "test.ReadText") {
		t.Errorf("test.ReadText survived:\n%s", got)
	}

	// Running it again finds nothing to fix and changes nothing.
	again, err := upgrade([]string{dir}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range again {
		if f.Rule == "renamed" || f.Rule == "reshaped" {
			t.Errorf("second run still reports %+v", f)
		}
	}
	if read(t, dir, "app.go") != got {
		t.Error("a second --fix changed the file")
	}
}

func TestUpgradeDropsAnImportThatBecomesUnused(t *testing.T) {
	withTestRules(t)
	dir := writeTree(t, map[string]string{"go.mod": "module example.com/app\n", "a.go": `package app

import (
	"github.com/Octophyn/graft/test"
)

func f(app *test.App, c any) string { return test.ReadText(app, c) }
`})
	// test is still used for test.App, so the import stays.
	if _, err := upgrade([]string{dir}, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, dir, "a.go"), `graft/test"`) {
		t.Fatal("an import that is still used was removed")
	}

	dir = writeTree(t, map[string]string{"go.mod": "module example.com/app\n", "b.go": `package app

import (
	"fmt"

	t "github.com/Octophyn/graft/test"
)

func f(app fakeApp, c any) { fmt.Println(t.ReadText(app, c)) }
`})
	if _, err := upgrade([]string{dir}, true); err != nil {
		t.Fatal(err)
	}
	got := read(t, dir, "b.go")
	if strings.Contains(got, "graft/test") || !strings.Contains(got, "app.ReadText(c)") {
		t.Fatalf("the unused import should be gone and the call rewritten:\n%s", got)
	}
}

func TestUpgradeReportsWhatItCannotFix(t *testing.T) {
	withTestRules(t)
	dir := writeTree(t, map[string]string{
		"go.mod": "module example.com/app\n\nrequire (\n\tgithub.com/Octophyn/graft v0.0.0\n\tgithub.com/Octophyn/graft/web v0.0.0 // indirect\n)\n\nreplace github.com/Octophyn/graft => ../graft\n",
		"a.go": `package app

import (
	"github.com/Octophyn/graft/actuator"
	"github.com/Octophyn/graft/jobs"
	"github.com/Octophyn/graft/web"
	"github.com/Octophyn/graft/web/ws"
)

var _ = actuator.NewHealth
var _ web.StreamSpec
var _ = web.ParseInt
var _ = ws.Text // web/ws graduated in phase 5: promised, no finding
var _ = web.Get // promised: no finding
var _ = jobs.Cron
`})
	fs, err := upgrade([]string{dir}, true) // --fix must leave these alone
	if err != nil {
		t.Fatal(err)
	}
	if n := len(byRule(fs, "removed")); n != 1 {
		t.Errorf("removed: %d", n)
	}
	if f := byRule(fs, "removed"); len(f) == 1 && (f[0].Severity != sevError || f[0].Fixable || f[0].Fixed) {
		t.Errorf("a removal is an error and not auto-fixable: %+v", f[0])
	}
	if n := len(byRule(fs, "experimental")); n != 1 { // web.StreamSpec
		t.Errorf("experimental: %d, want 1: %+v", n, fs)
	}
	if n := len(byRule(fs, "internal")); n != 1 {
		t.Errorf("internal: %d", n)
	}
	if pre := byRule(fs, "pre-1.0"); len(pre) != 1 || !strings.Contains(pre[0].Message, "jobs") {
		t.Errorf("pre-1.0 note: %+v", pre)
	}
	gm := byRule(fs, "go.mod")
	if len(gm) != 1 || !strings.Contains(gm[0].Message, "v0.0.0 (graft, web)") || !strings.Contains(gm[0].Message, "replace") {
		t.Errorf("go.mod note: %+v", gm)
	}
	for _, f := range fs {
		if strings.Contains(f.Message, "web.Get") {
			t.Errorf("a promised API was flagged: %+v", f)
		}
	}
}

func TestUpgradeFindsAndRegeneratesStaleGeneratedFiles(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"go.mod":       "module example.com/app\n\ngo 1.27\n",
		"app.go":       "package app\n",
		"graft_gen.go": "package app\n\n// from an older generator\n",
	})
	fs, err := upgrade([]string{dir}, false)
	if err != nil {
		t.Fatal(err)
	}
	if g := byRule(fs, "generated"); len(g) != 1 || g[0].Severity != sevError || !g[0].Fixable {
		t.Fatalf("stale generated file not reported: %+v", fs)
	}
	if _, err := upgrade([]string{dir}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "graft_gen.go")); err == nil {
		t.Error("--fix should regenerate (here: remove) the stale file, which has nothing to generate")
	}
	fs, _ = upgrade([]string{dir}, false)
	if len(byRule(fs, "generated")) != 0 {
		t.Errorf("still stale after --fix: %+v", fs)
	}
}

func TestUpgradeIgnoresGeneratedFilesAndVendorDirs(t *testing.T) {
	withTestRules(t)
	dir := writeTree(t, map[string]string{
		"go.mod":            "module example.com/app\n",
		"graft_gen.go":      "package app\n\nimport g \"github.com/Octophyn/graft\"\n\nvar _ = g.String\n",
		"vendor/x/x.go":     "package x\n\nimport g \"github.com/Octophyn/graft\"\n\nvar _ = g.String\n",
		"testdata/fix/f.go": "package x\n\nimport g \"github.com/Octophyn/graft\"\n\nvar _ = g.String\n",
	})
	fs, err := upgrade([]string{dir}, false)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(byRule(fs, "renamed")); n != 0 {
		t.Fatalf("generated, vendored and testdata files must not be scanned: %+v", fs)
	}
}

func TestUpgradeReportAndExitCodes(t *testing.T) {
	errs := []upFinding{{File: "a.go", Line: 3, Col: 5, Rule: "renamed", Severity: sevError, Message: "x", Fixable: true}}
	warns := []upFinding{{File: "a.go", Line: 3, Col: 5, Rule: "internal", Severity: sevWarning, Message: "y"}}
	var out bytes.Buffer
	if err := reportUpgrade(&out, errs, "text", sevError, false); err != exitError(1) {
		t.Errorf("an error finding must exit 1, got %v", err)
	}
	if !strings.Contains(out.String(), "a.go:3:5: error: x [fixable with --fix]") || !strings.Contains(out.String(), "1 fixable with --fix") {
		t.Errorf("report:\n%s", out.String())
	}
	if err := reportUpgrade(&bytes.Buffer{}, warns, "text", sevError, false); err != nil {
		t.Errorf("a warning must not fail by default: %v", err)
	}
	if err := reportUpgrade(&bytes.Buffer{}, warns, "text", sevWarning, false); err != exitError(1) {
		t.Errorf("--fail-on warning must fail on a warning: %v", err)
	}
	fixed := []upFinding{{Rule: "renamed", Severity: sevError, Message: "x", Fixable: true, Fixed: true}}
	if err := reportUpgrade(&bytes.Buffer{}, fixed, "text", sevError, true); err != nil {
		t.Errorf("a finding that was fixed must not fail the run: %v", err)
	}
	out.Reset()
	_ = reportUpgrade(&out, errs, "json", "none", false)
	if !strings.Contains(out.String(), `"rule": "renamed"`) {
		t.Errorf("json report:\n%s", out.String())
	}
	out.Reset()
	if err := reportUpgrade(&out, nil, "text", sevError, false); err != nil || !strings.Contains(out.String(), "nothing to upgrade") {
		t.Errorf("clean report: %v %q", err, out.String())
	}
}

// Under GitHub Actions the report uses workflow commands, so a warning shows
// as a warning (setup-go's problem matcher would make every line an error).
func TestUpgradeReportGitHubAnnotations(t *testing.T) {
	fs := []upFinding{
		{File: "e2e/a.go", Line: 3, Col: 5, Rule: "internal", Severity: sevWarning, Message: "50% off,\nnot promised"},
		{File: "e2e/go.mod", Rule: "version", Severity: sevInfo, Message: "note"},
		{Rule: "generated", Severity: sevError, Message: "stale", Fixable: true},
	}
	var out bytes.Buffer
	if err := reportUpgrade(&out, fs, "github", sevError, false); err != exitError(1) {
		t.Errorf("the github format must keep the exit code: %v", err)
	}
	for _, want := range []string{
		"::warning file=e2e/a.go,line=3,col=5,title=graft upgrade%3A internal::50%25 off,%0Anot promised\n",
		"::notice file=e2e/go.mod,title=graft upgrade%3A version::note\n",
		"::error title=graft upgrade%3A generated::stale [fixable with --fix]\n",
		"1 error(s), 1 warning(s), 1 note(s)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "e2e/a.go:3:5:") {
		t.Errorf("a file:line:col: line would be caught by the problem matcher:\n%s", out.String())
	}
}

// The rule table must agree with the frozen API (api/*.txt), or it rots: every
// rename target must exist in the baseline, and every name a rule says is gone
// or not promised must be absent from it.
func TestUpgradeRulesAgreeWithTheAPIBaselines(t *testing.T) {
	declared := map[string]map[string]bool{} // import path -> top-level names
	methods := map[string]bool{}
	for _, f := range []string{"core", "web", "db", "actuator", "security", "test"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "api", f+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		pkg := ""
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			switch fields[0] {
			case "pkg":
				pkg = fields[1]
				declared[pkg] = map[string]bool{}
			case "func", "type", "const", "var":
				name := fields[1]
				if i := strings.IndexAny(name, "([ "); i >= 0 {
					name = name[:i]
				}
				declared[pkg][name] = true
			case "method":
				if len(fields) >= 3 {
					name := fields[2]
					if i := strings.IndexAny(name, "("); i >= 0 {
						name = name[:i]
					}
					methods[pkg+" "+name] = true
				}
			}
		}
	}
	for _, r := range upgradeRules {
		names, known := declared[r.pkg]
		if !known {
			continue // a pre-1.0 module or an Experimental package: no baseline
		}
		switch {
		case r.to != "":
			if !names[r.to] {
				t.Errorf("rule %s.%s -> %s: the target is not in the API baseline", r.pkg, r.name, r.to)
			}
			fallthrough
		case r.id == "removed" || r.id == "experimental" || r.id == "unpromised" || r.id == "internal":
			if r.prefix {
				for n := range names {
					if strings.HasPrefix(n, r.name) && r.name != "" {
						t.Errorf("rule %s.%s* says it is not promised, but %s is in the baseline", r.pkg, r.name, n)
					}
				}
			} else if names[r.name] {
				t.Errorf("rule %s.%s says it is gone or not promised, but it is in the API baseline", r.pkg, r.name)
			}
		case r.id == "reshaped":
			if names[r.name] {
				t.Errorf("rule %s.%s: the old function is still in the baseline", r.pkg, r.name)
			}
			if !methods[r.pkg+" "+r.name] {
				t.Errorf("rule %s.%s: the new method %s is not in the baseline", r.pkg, r.name, r.name)
			}
		}
	}
}
