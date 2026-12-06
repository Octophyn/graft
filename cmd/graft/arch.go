package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// graft arch: architecture rules over the import graph, from graft.arch.yaml
// at the module root. The graph comes from go list (build tags, vendoring and
// module paths resolved as the compiler does); the line of an offending
// import from the file's import block.

const archFile = "graft.arch.yaml"

const archUsage = `graft arch check [--json] [--update-baseline] [--baseline file] [--rules graft.arch.yaml]
  Check the imports against the rules in graft.arch.yaml: features kept apart,
  layers importing only downwards, denied and allowed imports. Exits 1 on a
  violation of a rule with severity error (the default). --update-baseline
  records today's violations in .graft/arch-baseline.json; after that only new
  ones fail, and fixed ones are reported so the baseline can shrink.
graft arch graph [--format mermaid|dot] [--depth 3]
  The package dependency graph of the module, packages grouped to --depth
  path segments: for reviews and docs.
graft arch init
  Write a starter graft.arch.yaml from the module's layout (never overwrites).`

func cmdArch(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: %s", archUsage)
	}
	switch args[0] {
	case "check":
		return archCheckCmd(args[1:])
	case "graph":
		return archGraphCmd(args[1:])
	case "init":
		return archInitCmd(args[1:])
	}
	return fmt.Errorf("usage: %s", archUsage)
}

// ---- the package graph

type archPkg struct {
	path, rel, dir         string
	files, testFiles       []string
	imports, testImports   []string // testImports: of the _test.go files, both packages
	importLine             map[string]archPos
	testImportLine         map[string]archPos
	positionsLoaded        bool
	positionsLoadedForTest bool
}

type archPos struct {
	file string
	line int
}

type archGraph struct {
	module string
	pkgs   []*archPkg
	byPath map[string]*archPkg
	root   string
}

// loadArchGraph lists the module's packages in dir with go list.
func loadArchGraph(dir string) (*archGraph, error) {
	modData, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return nil, fmt.Errorf("graft arch runs at a module root (no go.mod here): %w", err)
	}
	m := regexp.MustCompile(`(?m)^module\s+("?)([^\s"]+)`).FindSubmatch(modData)
	if m == nil {
		return nil, errors.New("go.mod has no module line")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	g := &archGraph{module: string(m[2]), byPath: map[string]*archPkg{}, root: abs}
	cmd := exec.Command("go", "list", "-e", "-json=ImportPath,Dir,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles,Imports,TestImports,XTestImports,Error", "./...")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v\n%s", err, stderr.String())
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			ImportPath, Dir                              string
			GoFiles, CgoFiles, TestGoFiles, XTestGoFiles []string
			Imports, TestImports, XTestImports           []string
			Error                                        *struct{ Err string }
		}
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		if p.Error != nil && len(p.GoFiles)+len(p.TestGoFiles)+len(p.XTestGoFiles) == 0 {
			continue // not a package (no Go files)
		}
		ap := &archPkg{path: p.ImportPath, rel: g.rel(p.ImportPath), dir: p.Dir,
			files: append(p.GoFiles, p.CgoFiles...), testFiles: append(p.TestGoFiles, p.XTestGoFiles...), imports: p.Imports}
		seen := map[string]bool{}
		for _, imp := range append(p.TestImports, p.XTestImports...) {
			if imp != p.ImportPath && !seen[imp] {
				seen[imp] = true
				ap.testImports = append(ap.testImports, imp)
			}
		}
		sort.Strings(ap.testImports)
		g.pkgs = append(g.pkgs, ap)
		g.byPath[ap.path] = ap
	}
	sort.Slice(g.pkgs, func(i, j int) bool { return g.pkgs[i].path < g.pkgs[j].path })
	return g, nil
}

// rel is a module package's path relative to the module ("." for the root),
// or the import path itself for anything else.
func (g *archGraph) rel(path string) string {
	if path == g.module {
		return "."
	}
	if strings.HasPrefix(path, g.module+"/") {
		return path[len(g.module)+1:]
	}
	return path
}

func (g *archGraph) inModule(path string) bool {
	return path == g.module || strings.HasPrefix(path, g.module+"/")
}

// position finds the line of an import in the package's files.
func (p *archPkg) position(imp string, test bool) archPos {
	lines, loaded, files := &p.importLine, &p.positionsLoaded, p.files
	if test {
		lines, loaded, files = &p.testImportLine, &p.positionsLoadedForTest, p.testFiles
	}
	if !*loaded {
		*loaded = true
		*lines = map[string]archPos{}
		fset := token.NewFileSet()
		for _, f := range files {
			full := filepath.Join(p.dir, f)
			af, err := parser.ParseFile(fset, full, nil, parser.ImportsOnly)
			if err != nil {
				continue
			}
			for _, is := range af.Imports {
				ip, _ := strconv.Unquote(is.Path.Value)
				if _, ok := (*lines)[ip]; !ok {
					(*lines)[ip] = archPos{full, fset.Position(is.Pos()).Line}
				}
			}
		}
	}
	return (*lines)[imp]
}

// isStd reports a standard library import path.
func isStd(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".") && path != "C"
}

// ---- patterns

// archPattern matches import paths. Module-relative patterns ("internal/x/...",
// "./cmd/*") are anchored to the module path; "std" is the standard library;
// anything else is an import path ("database/sql", "github.com/x/y/...").
type archPattern struct {
	src     string
	std     bool
	re      *regexp.Regexp
	capture string // the {name} in the pattern, if any
	prefix  *regexp.Regexp
}

var captureRE = regexp.MustCompile(`^\{([a-z][a-z0-9_]*)\}$`)

func (g *archGraph) compile(src string) (*archPattern, error) {
	src = strings.TrimSpace(src)
	if src == "" {
		return nil, errors.New("empty pattern")
	}
	if src == "std" {
		return &archPattern{src: src, std: true}, nil
	}
	full := src
	switch {
	case src == "." || src == "./...":
		full = g.module + strings.TrimPrefix(src, ".")
	case strings.HasPrefix(src, "./"):
		full = g.module + "/" + src[2:]
	case g.inModule(src):
	case strings.Contains(strings.SplitN(src, "/", 2)[0], "."):
		// an external import path
	default:
		first := strings.SplitN(src, "/", 2)[0]
		if fi, err := os.Stat(filepath.Join(g.root, first)); err == nil && fi.IsDir() {
			full = g.module + "/" + src // a directory of the module
		}
	}
	p := &archPattern{src: src}
	segs := strings.Split(full, "/")
	var b, prefix strings.Builder
	b.WriteString("^")
	for i, s := range segs {
		sep := ""
		if i > 0 {
			sep = "/"
		}
		switch {
		case s == "..." && i == len(segs)-1:
			if i == 0 {
				b.WriteString(".*")
			} else {
				b.WriteString("(/.*)?")
			}
		case s == "...":
			return nil, fmt.Errorf("%q: ... may only end a pattern", src)
		case s == "*":
			b.WriteString(sep + "[^/]+")
		case captureRE.MatchString(s):
			if p.capture != "" {
				return nil, fmt.Errorf("%q: only one {name} per pattern", src)
			}
			p.capture = captureRE.FindStringSubmatch(s)[1]
			b.WriteString(sep + "([^/]+)")
			prefix.WriteString(b.String()[1:])
		case strings.ContainsAny(s, "{}*"):
			return nil, fmt.Errorf("%q: %q is not a path segment, * or {name}", src, s)
		default:
			b.WriteString(sep + regexp.QuoteMeta(s))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("%q: %w", src, err)
	}
	p.re = re
	if p.capture != "" {
		p.prefix = regexp.MustCompile("^" + prefix.String())
	}
	return p, nil
}

func (p *archPattern) match(path string) bool {
	if p.std {
		return isStd(path)
	}
	return p.re.MatchString(path)
}

// captured is the {name} value of path and the import path of its root
// ("internal/features/orders").
func (p *archPattern) captured(path string) (name, root string, ok bool) {
	m := p.re.FindStringSubmatch(path)
	if m == nil || p.capture == "" {
		return "", "", false
	}
	return m[1], p.prefix.FindString(path), true
}

type archPatterns []*archPattern

func (ps archPatterns) match(path string) bool {
	for _, p := range ps {
		if p.match(path) {
			return true
		}
	}
	return false
}

// ---- the rules file

// stringList is a YAML string or list of strings.
type stringList []string

func (s *stringList) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*s = []string{n.Value}
		return nil
	case yaml.SequenceNode:
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*s = l
		return nil
	}
	return fmt.Errorf("line %d: expected a string or a list of strings", n.Line)
}

type archRuleSpec struct {
	Name     string                 `yaml:"name"`
	Severity string                 `yaml:"severity"`
	Tests    bool                   `yaml:"tests"`
	Features string                 `yaml:"features"`
	Public   []string               `yaml:"public"`
	Layers   []map[string]yaml.Node `yaml:"layers"`
	Strict   bool                   `yaml:"strict"`
	From     stringList             `yaml:"from"`
	Except   stringList             `yaml:"except"`
	Deny     stringList             `yaml:"deny"`
	Allow    stringList             `yaml:"allow"`
}

type archLayer struct {
	name string
	pats archPatterns
}

type archRule struct {
	name, severity, kind string
	line                 int
	tests, strict        bool
	features             *archPattern
	public               []string
	layers               []archLayer
	from, except         archPatterns
	deny, allow          archPatterns
	allSources           []*archPattern // the patterns that select packages, for the stale-pattern warning
}

// loadArchRules reads and validates the rules file.
func loadArchRules(g *archGraph, path string) ([]*archRule, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Rules []yaml.Node `yaml:"rules"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(doc.Rules) == 0 {
		return nil, fmt.Errorf("%s: no rules (a list under rules:)", path)
	}
	var out []*archRule
	names := map[string]bool{}
	for _, n := range doc.Rules {
		bad := func(format string, a ...any) error {
			return fmt.Errorf("%s:%d: %s", path, n.Line, fmt.Sprintf(format, a...))
		}
		var spec archRuleSpec
		// Decode strictly: a typo in a key must not turn the rule off.
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		if err := enc.Encode(&n); err != nil {
			return nil, bad("%v", err)
		}
		d := yaml.NewDecoder(&buf)
		d.KnownFields(true)
		if err := d.Decode(&spec); err != nil {
			return nil, bad("%v", strings.TrimPrefix(err.Error(), "yaml: unmarshal errors:\n  "))
		}
		r := &archRule{name: spec.Name, severity: valueOr(spec.Severity, "error"), line: n.Line, tests: spec.Tests, strict: spec.Strict}
		if r.name == "" {
			return nil, bad("a rule needs a name")
		}
		if names[r.name] {
			return nil, bad("two rules are named %q", r.name)
		}
		names[r.name] = true
		if r.severity != "error" && r.severity != "warning" {
			return nil, bad("severity is error or warning")
		}
		compileAll := func(srcs []string) (archPatterns, error) {
			var ps archPatterns
			for _, s := range srcs {
				p, err := g.compile(s)
				if err != nil {
					return nil, bad("%v", err)
				}
				ps = append(ps, p)
			}
			return ps, nil
		}
		kinds := 0
		for _, set := range []bool{spec.Features != "", len(spec.Layers) > 0, len(spec.Deny) > 0, len(spec.Allow) > 0} {
			if set {
				kinds++
			}
		}
		if kinds != 1 {
			return nil, bad("rule %q needs exactly one of features, layers, deny or allow", r.name)
		}
		switch {
		case spec.Features != "":
			r.kind = "features"
			p, err := g.compile(spec.Features)
			if err != nil {
				return nil, bad("%v", err)
			}
			if p.capture == "" {
				return nil, bad("features: the pattern names the feature with {name}, e.g. internal/features/{feature}/...")
			}
			r.features, r.public, r.allSources = p, spec.Public, []*archPattern{p}
			for _, pub := range spec.Public {
				if strings.HasPrefix(pub, "/") || strings.Contains(pub, "..") {
					return nil, bad("public: %q is a path inside the feature, e.g. api", pub)
				}
			}
		case len(spec.Layers) > 0:
			r.kind = "layers"
			if len(spec.Layers) < 2 {
				return nil, bad("layers needs at least two layers")
			}
			for _, l := range spec.Layers {
				if len(l) != 1 {
					return nil, bad("each layer is one `name: pattern` (or a list of patterns)")
				}
				for name, node := range l {
					var srcs stringList
					if err := node.Decode(&srcs); err != nil {
						return nil, bad("layer %s: %v", name, err)
					}
					ps, err := compileAll(srcs)
					if err != nil {
						return nil, err
					}
					r.layers = append(r.layers, archLayer{name, ps})
					r.allSources = append(r.allSources, ps...)
				}
			}
		default:
			r.kind = "deny"
			if len(spec.Allow) > 0 {
				r.kind = "allow"
			}
			if len(spec.From) == 0 {
				return nil, bad("rule %q: from names the packages it applies to", r.name)
			}
			if r.from, err = compileAll(spec.From); err != nil {
				return nil, err
			}
			if r.except, err = compileAll(spec.Except); err != nil {
				return nil, err
			}
			if r.deny, err = compileAll(spec.Deny); err != nil {
				return nil, err
			}
			if r.allow, err = compileAll(spec.Allow); err != nil {
				return nil, err
			}
			r.allSources = r.from
		}
		if r.kind != "deny" && r.kind != "allow" && (len(spec.From) > 0 || len(spec.Except) > 0) {
			return nil, bad("from and except belong to deny and allow rules")
		}
		if r.kind != "features" && len(spec.Public) > 0 {
			return nil, bad("public belongs to a features rule")
		}
		out = append(out, r)
	}
	return out, nil
}

// ---- checking

// ArchViolation is one import that breaks a rule.
type ArchViolation struct {
	Rule      string `json:"rule"`
	Severity  string `json:"severity"`
	Package   string `json:"package"`
	Import    string `json:"import"`
	File      string `json:"file,omitempty"`
	Line      int    `json:"line,omitempty"`
	Message   string `json:"message"`
	Baselined bool   `json:"baselined,omitempty"`
}

func (v ArchViolation) key() string { return v.Rule + "|" + v.Package + "|" + v.Import }

// checkArch applies the rules to the graph; warnings are about the rules
// themselves (a pattern that matches no package).
func checkArch(g *archGraph, rules []*archRule) (vs []ArchViolation, warnings []string) {
	for _, r := range rules {
		for _, p := range r.allSources {
			used := false
			for _, pkg := range g.pkgs {
				if p.match(pkg.path) {
					used = true
					break
				}
			}
			if !used {
				warnings = append(warnings, fmt.Sprintf("rule %q: %s matches no package of the module", r.name, p.src))
			}
		}
		for _, pkg := range g.pkgs {
			check := func(imports []string, test bool) {
				for _, imp := range imports {
					msg := r.violation(g, pkg.path, imp)
					if msg == "" {
						continue
					}
					pos := pkg.position(imp, test)
					file := pos.file
					if rel, err := filepath.Rel(g.root, file); err == nil && file != "" {
						file = rel
					}
					vs = append(vs, ArchViolation{Rule: r.name, Severity: r.severity, Package: g.rel(pkg.path), Import: g.rel(imp),
						File: file, Line: pos.line, Message: msg})
				}
			}
			check(pkg.imports, false)
			if r.tests {
				check(pkg.testImports, true)
			}
		}
	}
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].File != vs[j].File {
			return vs[i].File < vs[j].File
		}
		return vs[i].Line < vs[j].Line
	})
	return vs, warnings
}

// violation explains why from may not import imp under r, or returns "".
func (r *archRule) violation(g *archGraph, from, imp string) string {
	rel := g.rel
	switch r.kind {
	case "features":
		fa, _, ok := r.features.captured(from)
		if !ok {
			return ""
		}
		fb, root, ok := r.features.captured(imp)
		if !ok || fb == fa {
			return ""
		}
		for _, pub := range r.public {
			pubPath := root + "/" + strings.Trim(pub, "/")
			if imp == pubPath || strings.HasPrefix(imp, pubPath+"/") {
				return ""
			}
		}
		if len(r.public) == 0 {
			return fmt.Sprintf("feature %s may not import feature %s", fa, fb)
		}
		pubs := make([]string, len(r.public))
		for i, p := range r.public {
			pubs[i] = rel(root + "/" + strings.Trim(p, "/"))
		}
		return fmt.Sprintf("feature %s may only use %s through %s", fa, fb, strings.Join(pubs, ", "))
	case "layers":
		li, ii := -1, -1
		for i, l := range r.layers {
			if li < 0 && l.pats.match(from) {
				li = i
			}
			if ii < 0 && l.pats.match(imp) {
				ii = i
			}
		}
		if li < 0 || ii < 0 || ii == li {
			return ""
		}
		if ii < li {
			return fmt.Sprintf("layer %s may not import the layer above it, %s", r.layers[li].name, r.layers[ii].name)
		}
		if r.strict && ii > li+1 {
			return fmt.Sprintf("layer %s may only import the layer directly below it (%s), not %s", r.layers[li].name, r.layers[li+1].name, r.layers[ii].name)
		}
		return ""
	case "deny":
		if !r.from.match(from) || r.except.match(from) {
			return ""
		}
		if r.deny.match(imp) {
			return fmt.Sprintf("%s may not import %s", rel(from), rel(imp))
		}
	case "allow":
		if !r.from.match(from) || r.except.match(from) {
			return ""
		}
		if from == imp || r.allow.match(imp) {
			return ""
		}
		srcs := make([]string, len(r.allow))
		for i, p := range r.allow {
			srcs[i] = p.src
		}
		return fmt.Sprintf("%s may only import %s", rel(from), strings.Join(srcs, ", "))
	}
	return ""
}

// ---- graft arch check

const archBaselineFile = ".graft/arch-baseline.json"

func archCheckCmd(args []string) error {
	asJSON, update := hasBool(args, "json"), hasBool(args, "update-baseline")
	pos, flags, err := parseArgs(stripBool(stripBool(args, "json"), "update-baseline"), "baseline", "rules")
	if err != nil || len(pos) > 0 {
		return fmt.Errorf("usage: %s", archUsage)
	}
	g, err := loadArchGraph(".")
	if err != nil {
		return err
	}
	rules, err := loadArchRules(g, valueOr(flags["rules"], archFile))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no %s here: graft arch init writes a starter file", archFile)
	}
	if err != nil {
		return err
	}
	vs, warnings := checkArch(g, rules)
	basePath := valueOr(flags["baseline"], archBaselineFile)
	if update {
		keys := make([]string, 0, len(vs))
		for _, v := range vs {
			keys = append(keys, v.key())
		}
		sort.Strings(keys)
		keys = dedupe(keys)
		if err := os.MkdirAll(filepath.Dir(basePath), 0o755); err != nil {
			return err
		}
		b, _ := json.MarshalIndent(map[string]any{"violations": keys}, "", "  ")
		if err := os.WriteFile(basePath, append(b, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s: %d violation(s) accepted for now; new ones fail\n", basePath, len(keys))
		return nil
	}
	baseline := map[string]bool{}
	if b, err := os.ReadFile(basePath); err == nil {
		var doc struct {
			Violations []string `json:"violations"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			return fmt.Errorf("%s: %w", basePath, err)
		}
		for _, k := range doc.Violations {
			baseline[k] = true
		}
	}
	seen := map[string]bool{}
	failing := 0
	for i := range vs {
		seen[vs[i].key()] = true
		if baseline[vs[i].key()] {
			vs[i].Baselined = true
		} else if vs[i].Severity == "error" {
			failing++
		}
	}
	var fixed []string
	for k := range baseline {
		if !seen[k] {
			fixed = append(fixed, k)
		}
	}
	sort.Strings(fixed)
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"violations": vs, "warnings": warnings, "fixed_from_baseline": fixed}); err != nil {
			return err
		}
	} else {
		printArch(vs, warnings, fixed, len(rules), len(g.pkgs))
	}
	if failing > 0 {
		return exitError(1)
	}
	return nil
}

func dedupe(s []string) []string {
	out := s[:0]
	for i, x := range s {
		if i == 0 || x != s[i-1] {
			out = append(out, x)
		}
	}
	return out
}

func printArch(vs []ArchViolation, warnings, fixed []string, rules, pkgs int) {
	newN, baselined := 0, 0
	for _, v := range vs {
		if v.Baselined {
			baselined++
			continue
		}
		newN++
		where := v.Package
		if v.File != "" {
			where = fmt.Sprintf("%s:%d", v.File, v.Line)
		}
		fmt.Printf("%s: %s imports %s\n    %s [%s, %s]\n", where, v.Package, v.Import, v.Message, v.Rule, v.Severity)
	}
	for _, w := range warnings {
		fmt.Println("warning:", w)
	}
	if len(fixed) > 0 {
		fmt.Printf("%d baselined violation(s) are fixed: run graft arch check --update-baseline to drop them\n", len(fixed))
	}
	summary := fmt.Sprintf("%d rule(s), %d package(s): %d violation(s)", rules, pkgs, newN)
	if baselined > 0 {
		summary += fmt.Sprintf(", %d baselined", baselined)
	}
	fmt.Println(summary)
}

// ---- graft arch graph

func archGraphCmd(args []string) error {
	pos, flags, err := parseArgs(args, "format", "depth")
	if err != nil || len(pos) > 0 {
		return fmt.Errorf("usage: %s", archUsage)
	}
	format := valueOr(flags["format"], "mermaid")
	if format != "mermaid" && format != "dot" {
		return errors.New("--format is mermaid or dot")
	}
	depth, err := strconv.Atoi(valueOr(flags["depth"], "3"))
	if err != nil || depth < 1 {
		return errors.New("--depth is a positive number of path segments")
	}
	g, err := loadArchGraph(".")
	if err != nil {
		return err
	}
	fmt.Print(renderArchGraph(g, format, depth))
	return nil
}

// group is a module package cut to depth path segments.
func group(rel string, depth int) string {
	segs := strings.Split(rel, "/")
	if len(segs) > depth {
		segs = segs[:depth]
	}
	return strings.Join(segs, "/")
}

func renderArchGraph(g *archGraph, format string, depth int) string {
	nodes := map[string]bool{}
	edges := map[[2]string]int{}
	for _, p := range g.pkgs {
		from := group(p.rel, depth)
		nodes[from] = true
		for _, imp := range p.imports {
			if !g.inModule(imp) {
				continue
			}
			to := group(g.rel(imp), depth)
			if to != from {
				edges[[2]string{from, to}]++
			}
		}
	}
	names := sortedMapKeys(nodes)
	ids := map[string]string{}
	for i, n := range names {
		ids[n] = "n" + strconv.Itoa(i)
	}
	ek := make([][2]string, 0, len(edges))
	for e := range edges {
		ek = append(ek, e)
	}
	sort.Slice(ek, func(i, j int) bool { return ek[i][0]+"\x00"+ek[i][1] < ek[j][0]+"\x00"+ek[j][1] })
	var b strings.Builder
	if format == "dot" {
		fmt.Fprintf(&b, "digraph %q {\n  rankdir=LR;\n  node [shape=box];\n", g.module)
		for _, n := range names {
			fmt.Fprintf(&b, "  %s [label=%q];\n", ids[n], n)
		}
		for _, e := range ek {
			fmt.Fprintf(&b, "  %s -> %s;\n", ids[e[0]], ids[e[1]])
		}
		b.WriteString("}\n")
		return b.String()
	}
	b.WriteString("graph LR\n")
	for _, n := range names {
		fmt.Fprintf(&b, "  %s[\"%s\"]\n", ids[n], strings.ReplaceAll(n, `"`, `'`))
	}
	for _, e := range ek {
		fmt.Fprintf(&b, "  %s --> %s\n", ids[e[0]], ids[e[1]])
	}
	return b.String()
}

// ---- graft arch init

func archInitCmd(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: %s", archUsage)
	}
	if _, err := os.Stat(archFile); err == nil {
		return fmt.Errorf("%s already exists: edit it, or remove it first", archFile)
	}
	g, err := loadArchGraph(".")
	if err != nil {
		return err
	}
	src := archStarter(g)
	if err := os.WriteFile(archFile, []byte(src), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s; review it, then run graft arch check (graft check runs it too)\n", archFile)
	return nil
}

// archStarter proposes rules from the layout: feature directories, layer
// directories, cmd/.
func archStarter(g *archGraph) string {
	dirs := map[string]map[string]bool{} // parent -> children with packages
	for _, p := range g.pkgs {
		if p.rel == "." {
			continue
		}
		segs := strings.Split(p.rel, "/")
		for i := 1; i < len(segs); i++ {
			parent := strings.Join(segs[:i], "/")
			if dirs[parent] == nil {
				dirs[parent] = map[string]bool{}
			}
			dirs[parent][segs[i]] = true
		}
	}
	var b strings.Builder
	b.WriteString("# Architecture rules, checked by graft arch check (and graft check).\n")
	b.WriteString("# Patterns: module-relative (internal/x/...), import paths (database/sql),\n")
	b.WriteString("# std (the standard library); ... is any depth, * one segment, {name} a capture.\n")
	b.WriteString("rules:\n")
	wrote := 0
	for _, parent := range []string{"internal/features", "internal/modules", "internal/domains", "features", "modules"} {
		if len(dirs[parent]) >= 2 {
			fmt.Fprintf(&b, "  - name: features are isolated\n    features: %s/{feature}/...\n    public: [api]   # what other features may import\n", parent)
			wrote++
			break
		}
	}
	layerNames := []struct {
		name string
		dirs []string
	}{
		{"handlers", []string{"handler", "handlers", "http", "api", "transport", "web"}},
		{"services", []string{"service", "services", "app", "usecase", "usecases"}},
		{"store", []string{"store", "storage", "repository", "repo", "db", "persistence"}},
	}
	for _, base := range []string{"internal", "."} {
		var found []string
		for _, ln := range layerNames {
			for _, d := range ln.dirs {
				rel := d
				if base != "." {
					rel = base + "/" + d
				}
				if _, ok := g.byPath[g.module+"/"+rel]; ok || len(dirs[rel]) > 0 {
					found = append(found, fmt.Sprintf("      - %s: %s/...\n", ln.name, rel))
					break
				}
			}
		}
		if len(found) >= 2 {
			b.WriteString("  - name: layers import downwards\n    layers:\n")
			for _, f := range found {
				b.WriteString(f)
			}
			wrote++
			break
		}
	}
	if len(dirs["cmd"]) > 0 {
		b.WriteString("  - name: commands stay thin\n    from: cmd/...\n    deny: [database/sql]\n    severity: warning\n")
		wrote++
	}
	if wrote == 0 {
		b.WriteString("  - name: internal packages do not use the web layer\n    from: internal/...\n    deny: [github.com/Octophyn/graft/web]\n    severity: warning\n")
	}
	b.WriteString(`
# More examples:
#  - name: the domain is pure
#    from: internal/domain/...
#    deny: [database/sql, github.com/Octophyn/graft/db, github.com/Octophyn/graft/web]
#  - name: only the store touches the database
#    from: ./...
#    except: [internal/store/...]
#    deny: [github.com/Octophyn/graft/db]
#  - name: commands use only the app package
#    from: cmd/...
#    allow: [std, internal/app/..., github.com/Octophyn/graft/...]
`)
	return b.String()
}
