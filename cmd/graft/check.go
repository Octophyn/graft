package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// goSources lists the project's Go files: everything under the current
// directory except vendor, testdata, hidden directories and nested modules.
func goSources() ([]string, error) {
	var files []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != "." && (name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return filepath.SkipDir
			}
			if path != "." {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir // another module
				}
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			files = append(files, path)
		}
		return nil
	})
	return files, err
}

const fmtUsage = `graft fmt [--check]
  Format every Go file of the project (gofmt). --check changes nothing and
  fails if a file is not formatted, listing it.`

func cmdFmt(args []string) error {
	check := hasBool(args, "check")
	if len(stripBool(args, "check")) > 0 {
		return fmt.Errorf("unexpected arguments\n%s", fmtUsage)
	}
	files, err := goSources()
	if err != nil {
		return err
	}
	var bad []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		out, err := format.Source(src)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if bytes.Equal(src, out) {
			continue
		}
		if check {
			bad = append(bad, f)
			continue
		}
		if err := os.WriteFile(f, out, 0o644); err != nil {
			return err
		}
		fmt.Println("formatted", f)
	}
	if len(bad) > 0 {
		for _, f := range bad {
			fmt.Println("not formatted:", f)
		}
		return fmt.Errorf("%d file(s) need graft fmt", len(bad))
	}
	return nil
}

func cmdVet(args []string) error {
	return goCmd(nil, append([]string{"vet"}, defaultPkgs(args)...)...)
}

func defaultPkgs(args []string) []string {
	if len(args) == 0 {
		return []string{"./..."}
	}
	return args
}

const testUsage = `graft test [packages] [--no-race] [--cover] [--min-coverage N] [-- go test flags]
  go test with the race detector on and the test cache off (-count=1).
  --cover prints the total statement coverage; --min-coverage N fails below
  N percent.`

func cmdTest(args []string) error {
	extra := []string{}
	for i, a := range args {
		if a == "--" {
			extra, args = args[i+1:], args[:i]
			break
		}
	}
	noRace, cover := hasBool(args, "no-race"), hasBool(args, "cover")
	args = stripBool(stripBool(args, "no-race"), "cover")
	pos, flags, err := parseArgs(args, "min-coverage")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, testUsage)
	}
	var min float64
	if v := flags["min-coverage"]; v != "" {
		if min, err = strconv.ParseFloat(v, 64); err != nil || min < 0 || min > 100 {
			return fmt.Errorf("--min-coverage must be a percentage")
		}
		cover = true
	}
	goArgs := []string{"test", "-count=1"}
	if !noRace {
		goArgs = append(goArgs, "-race")
	}
	var profile string
	if cover {
		f, err := os.CreateTemp("", "graft-cover-*.out")
		if err != nil {
			return err
		}
		f.Close()
		profile = f.Name()
		defer os.Remove(profile)
		goArgs = append(goArgs, "-coverprofile="+profile, "-coverpkg=./...")
	}
	goArgs = append(append(goArgs, extra...), defaultPkgs(pos)...)
	if err := goCmd(nil, goArgs...); err != nil {
		return err
	}
	if !cover {
		return nil
	}
	out, err := exec.Command("go", "tool", "cover", "-func="+profile).Output()
	if err != nil {
		return fmt.Errorf("go tool cover: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	last := strings.Fields(lines[len(lines)-1])
	total, _ := strconv.ParseFloat(strings.TrimSuffix(last[len(last)-1], "%"), 64)
	fmt.Printf("total coverage: %.1f%%\n", total)
	if min > 0 && total < min {
		return fmt.Errorf("coverage %.1f%% is below --min-coverage %.1f%%", total, min)
	}
	return nil
}

const vulnUsage = `graft vuln [packages]
  Known vulnerabilities in the code the application can actually call
  (govulncheck, which needs network access to vuln.go.dev). Uses govulncheck
  from PATH, or runs the latest with go run.`

func cmdVuln(args []string) error {
	pkgs := defaultPkgs(args)
	if p, err := exec.LookPath("govulncheck"); err == nil {
		cmd := exec.Command(p, pkgs...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("govulncheck: %w", err)
		}
		return nil
	}
	return goCmd(nil, append([]string{"run", "golang.org/x/vuln/cmd/govulncheck@latest"}, pkgs...)...)
}

// ---- lint

const lintUsage = `graft lint [--fail-on warning|none]
  Graft-specific checks of the source, beyond go vet:
    sql-concat          a query built with + or fmt.Sprintf from variables, instead
                        of placeholders (SQL injection)
    background-context  context.Background() or context.TODO() inside a function
                        that has a ctx: the call leaves the request's transaction,
                        deadline, trace and tenant behind
  Silence one finding with a "graft:ignore <rule>" comment on the line or the
  line above.`

type lintFinding struct {
	pos        token.Position
	rule, text string
}

func cmdLint(args []string) error {
	_, flags, err := parseArgs(args, "fail-on")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, lintUsage)
	}
	failOn := flags["fail-on"]
	if failOn == "" {
		failOn = "warning"
	}
	if failOn != "warning" && failOn != "none" {
		return fmt.Errorf("--fail-on is warning or none")
	}
	files, err := goSources()
	if err != nil {
		return err
	}
	var findings []lintFinding
	for _, f := range files {
		if strings.HasSuffix(f, "graft_gen.go") {
			continue
		}
		got, err := lintFile(f)
		if err != nil {
			return err
		}
		findings = append(findings, got...)
	}
	sort.Slice(findings, func(i, j int) bool {
		a, b := findings[i].pos, findings[j].pos
		return a.Filename < b.Filename || a.Filename == b.Filename && a.Line < b.Line
	})
	for _, f := range findings {
		fmt.Printf("%s:%d: %s: %s\n", f.pos.Filename, f.pos.Line, f.rule, f.text)
	}
	if len(findings) > 0 && failOn == "warning" {
		return fmt.Errorf("%d lint finding(s)", len(findings))
	}
	return nil
}

var sqlMethods = map[string]bool{"Exec": true, "Query": true, "QueryRow": true, "QueryOne": true, "QueryAll": true,
	"ExecContext": true, "QueryContext": true, "QueryRowContext": true}

// safeSQLPart reports whether e may appear in a concatenated query: a
// literal, or a call that produces SQL syntax rather than data (placeholders,
// quoted identifiers).
func safeSQLPart(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.BasicLit:
		return true
	case *ast.ParenExpr:
		return safeSQLPart(x.X)
	case *ast.BinaryExpr:
		return x.Op == token.ADD && safeSQLPart(x.X) && safeSQLPart(x.Y)
	case *ast.CallExpr:
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			switch sel.Sel.Name {
			case "Placeholder", "Quote", "ph", "phs":
				return true
			}
		}
		if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "ph" || id.Name == "phs") {
			return true
		}
	}
	return false
}

func lintFile(path string) ([]lintFinding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	ignored := map[int]string{} // line -> comment text
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.Contains(c.Text, "graft:ignore") {
				ignored[fset.Position(c.Pos()).Line] = c.Text
			}
		}
	}
	var out []lintFinding
	report := func(n ast.Node, rule, text string) {
		p := fset.Position(n.Pos())
		for _, line := range []int{p.Line, p.Line - 1} {
			if c, ok := ignored[line]; ok && strings.Contains(c, rule) {
				return
			}
		}
		out = append(out, lintFinding{p, rule, text})
	}
	var funcs []*ast.FuncType // enclosing functions, innermost last
	var walk func(n ast.Node) bool
	walk = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body == nil {
				return false
			}
			funcs = append(funcs, x.Type)
			ast.Inspect(x.Body, walk)
			funcs = funcs[:len(funcs)-1]
			return false
		case *ast.FuncLit:
			funcs = append(funcs, x.Type)
			ast.Inspect(x.Body, walk)
			funcs = funcs[:len(funcs)-1]
			return false
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "context" && (sel.Sel.Name == "Background" || sel.Sel.Name == "TODO") {
				if len(funcs) > 0 && hasCtxParam(funcs[len(funcs)-1]) {
					report(x, "background-context", "context."+sel.Sel.Name+"() inside a function that has a ctx: pass ctx on")
				}
			}
			if sqlMethods[sel.Sel.Name] {
				for _, a := range x.Args {
					if bin, ok := a.(*ast.BinaryExpr); ok && bin.Op == token.ADD && !safeSQLPart(bin) {
						report(a, "sql-concat", "query built by concatenating values: use placeholders and pass the values as arguments")
					}
					if call, ok := a.(*ast.CallExpr); ok {
						if s, ok := call.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Sprintf" {
							if p, ok := s.X.(*ast.Ident); ok && p.Name == "fmt" {
								report(a, "sql-concat", "query built with fmt.Sprintf: use placeholders and pass the values as arguments")
							}
						}
					}
				}
			}
		}
		return true
	}
	ast.Inspect(file, walk)
	return out, nil
}

// hasCtxParam reports whether a function has a context.Context parameter.
func hasCtxParam(ft *ast.FuncType) bool {
	if ft.Params == nil {
		return false
	}
	for _, f := range ft.Params.List {
		if sel, ok := f.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" {
			if p, ok := sel.X.(*ast.Ident); ok && p.Name == "context" {
				return true
			}
		}
	}
	return false
}

// ---- check

const checkUsage = `graft check [pkg] [--profile prod] [--skip step,...] [--offline] [--fail-fast]
  The quality gate for an application's CI, one step after another:
    fmt       every file gofmt-formatted
    vet       go vet
    lint      graft lint
    generate  graft_gen.go files present and current (when the project uses them)
    test      go test -race
    vuln      govulncheck (needs network; --offline skips it)
    doctor    graft doctor --profile <profile> --fail-on error: the app wires, its
              configuration for that profile binds and validates, and its
              production-readiness checks pass
    upgrade   graft upgrade --fail-on error: no use of removed or renamed API
    arch      graft arch check: the rules of graft.arch.yaml (when there is one)
  Every step runs (unless --fail-fast) and a summary follows; the exit status
  is non-zero if any failed. The doctor step builds the application with the
  profile's configuration: provide the environment variables it requires
  (database DSN, secrets), or check another profile with --profile.`

func cmdCheck(args []string) error {
	offline, failFast := hasBool(args, "offline"), hasBool(args, "fail-fast")
	args = stripBool(stripBool(args, "offline"), "fail-fast")
	pos, flags, err := parseArgs(args, "profile", "skip")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, checkUsage)
	}
	pkg := "."
	if len(pos) > 0 {
		pkg = pos[0]
	}
	profile := flags["profile"]
	if profile == "" {
		profile = "prod"
	}
	skip := map[string]bool{}
	for _, s := range strings.Split(flags["skip"], ",") {
		if s = strings.TrimSpace(s); s != "" {
			skip[s] = true
		}
	}
	if offline {
		skip["vuln"] = true
	}
	usesGenerate := false
	if files, err := goSources(); err == nil {
		for _, f := range files {
			if strings.HasSuffix(f, "graft_gen.go") {
				usesGenerate = true
				break
			}
		}
	}
	steps := []struct {
		name string
		run  func() error
	}{
		{"fmt", func() error { return cmdFmt([]string{"--check"}) }},
		{"vet", func() error { return cmdVet(nil) }},
		{"lint", func() error { return cmdLint(nil) }},
		{"generate", func() error {
			if !usesGenerate {
				return errSkipped
			}
			return cmdGenerate([]string{"--check", "./..."})
		}},
		{"test", func() error { return cmdTest(nil) }},
		{"vuln", func() error { return cmdVuln(nil) }},
		{"doctor", func() error { return cmdDoctor([]string{pkg, "--profile", profile, "--fail-on", "error"}) }},
		{"upgrade", func() error { return cmdUpgrade([]string{"--fail-on", "error", "."}) }},
		{"arch", func() error {
			if _, err := os.Stat(archFile); err != nil {
				return errSkipped
			}
			return archCheckCmd(nil)
		}},
	}
	type result struct {
		name, status string
		took         time.Duration
	}
	var results []result
	failed := 0
	for _, s := range steps {
		if skip[s.name] {
			results = append(results, result{s.name, "skipped", 0})
			continue
		}
		fmt.Printf("\n==> %s\n", s.name)
		start := time.Now()
		err := s.run()
		r := result{s.name, "ok", time.Since(start)}
		switch {
		case errors.Is(err, errSkipped):
			r.status = "skipped (not used)"
		case err != nil:
			r.status = "FAILED: " + err.Error()
			failed++
		}
		results = append(results, r)
		if err != nil && !errors.Is(err, errSkipped) && failFast {
			break
		}
	}
	fmt.Println("\ngraft check")
	for _, r := range results {
		took := ""
		if r.took > 0 {
			took = r.took.Round(100 * time.Millisecond).String()
		}
		fmt.Printf("  %-9s %-8s %s\n", r.name, took, r.status)
	}
	if failed > 0 {
		return fmt.Errorf("%d step(s) failed", failed)
	}
	return nil
}

var errSkipped = errors.New("skipped")
