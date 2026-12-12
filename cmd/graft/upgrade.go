package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// `graft upgrade` looks at an application written against an earlier Graft and
// says what has to change to build and run on this one. It reads source (it does
// not type-check or build), so it is conservative: it reports what it can prove
// from the text and rewrites only what is a mechanical, unambiguous substitution.
//
//	graft upgrade [dir ...] [--fix] [--format text|json|github] [--fail-on error|warning|none]
//
// What it checks:
//
//   - source: uses of API that was renamed, removed or reshaped (rules below), and
//     of API that is exported but not promised (Internal/Experimental), by
//     package-qualified name through the file's own import aliases;
//   - go.mod: which Graft modules and versions are required, and whether a local
//     replace is in use;
//   - imports: which pre-1.0 modules the application depends on (DevDocs/reference/stability.md);
//   - generated files: out of date with this generator (graft generate --check).
//
// --fix applies the rewrites that are safe: pure renames and reshaped calls.
// Generated files are regenerated. Everything else is reported with what to
// do instead. It is safe to run twice.

const (
	sevError   = "error"   // the build or startup breaks
	sevWarning = "warning" // works today, not promised or deprecated
	sevInfo    = "info"    // worth knowing
)

const graftPath = "github.com/Octophyn/graft"

type upFinding struct {
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Col      int    `json:"col,omitempty"`
	Rule     string `json:"rule"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Fixable  bool   `json:"fixable,omitempty"`
	Fixed    bool   `json:"fixed,omitempty"`
}

// upRule describes one thing that changed in package pkg (an import path).
type upRule struct {
	pkg, name string // package-qualified identifier, e.g. graft.String
	prefix    bool   // name is a prefix (Parse matches ParseInt, ParseUUID...)
	id        string
	severity  string
	msg       string
	to        string // rename target (a fixable rule)
	reshape   func(src []byte, call *ast.CallExpr, fset *token.FileSet) (string, bool)
}

// upgradeRules is the table of changes that can break a user. Add a rule here
// with every such change, and record the change in CHANGELOG.md.
var upgradeRules = []upRule{
	// Empty: nothing has been released yet, so no user has code to upgrade.
	// Entries look like:
	//	{pkg: graftPath + "/web", name: "Old", id: "renamed", severity: sevError, to: "New", msg: "web.Old is now web.New"}
	//	{pkg: graftPath + "/web", name: "Gone", id: "removed", severity: sevError, msg: "web.Gone is gone: use ..."}
	// A rule with reshape rewrites a call whose shape changed (see upRule).
}

// Exported but not promised (DevDocs/reference/stability.md, "What is not promised"): every
// top-level name in the generated table unpromised.txt. Hand-written code that
// uses them can break in any release. They come after the rules above, so a
// removal or rename is reported as such.
func init() { upgradeRules = append(upgradeRules, unpromisedRules(unpromisedTable)...) }

// moduleStatus says, for each import path prefix, whether the package carries
// the v1 promise (DevDocs/reference/stability.md).
var preV1 = map[string]string{
	graftPath + "/cache":      "cache",
	graftPath + "/events":     "events",
	graftPath + "/jobs":       "jobs",
	graftPath + "/messaging":  "messaging",
	graftPath + "/outbox":     "outbox",
	graftPath + "/otel":       "otel",
	graftPath + "/httpclient": "httpclient",
	graftPath + "/resilience": "resilience",
	graftPath + "/rpc":        "rpc",
	graftPath + "/secrets":    "secrets",
	graftPath + "/tenancy":    "tenancy",
	// Nested modules of the v1 security module: their own go.mod, not its promise.
	graftPath + "/security/authserver": "security/authserver",
	graftPath + "/security/oauth2":     "security/oauth2",
	graftPath + "/security/passwordx":  "security/passwordx",
	graftPath + "/security/webauthn":   "security/webauthn",
	// Nested modules of the v1 web module.
	graftPath + "/web/msgpack":  "web/msgpack",
	graftPath + "/web/protobuf": "web/protobuf",
}

func cmdUpgrade(args []string) error {
	var fix bool
	var rest []string
	for _, a := range args {
		if a == "--fix" {
			fix = true
			continue
		}
		rest = append(rest, a)
	}
	pos, flags, err := parseArgs(rest, "format", "fail-on")
	if err != nil {
		return err
	}
	format_, failOn := flags["format"], flags["fail-on"]
	if format_ == "" {
		format_ = "text"
		// In GitHub Actions, setup-go's problem matcher turns every
		// "file.go:line:col: message" line into an error annotation, warnings
		// included: report through workflow commands, with the real severity.
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			format_ = "github"
		}
	}
	if format_ != "text" && format_ != "json" && format_ != "github" {
		return fmt.Errorf("--format must be text, json or github")
	}
	if failOn == "" {
		failOn = sevError
	}
	if failOn != sevError && failOn != sevWarning && failOn != "none" {
		return fmt.Errorf("--fail-on must be error, warning or none")
	}
	if len(pos) == 0 {
		pos = []string{"."}
	}
	findings, err := upgrade(pos, fix)
	if err != nil {
		return err
	}
	return reportUpgrade(os.Stdout, findings, format_, failOn, fix)
}

// upgrade runs every check over the given directories (each is scanned
// recursively) and returns the findings, sorted.
func upgrade(dirs []string, fix bool) ([]upFinding, error) {
	var out []upFinding
	files := map[string]bool{}
	var goMods []string
	for _, d := range dirs {
		root, err := filepath.Abs(strings.TrimSuffix(d, "/..."))
		if err != nil {
			return nil, err
		}
		err = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := e.Name()
			if e.IsDir() {
				if p != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "vendor" || name == "testdata" || name == "node_modules") {
					return fs.SkipDir
				}
				return nil
			}
			switch {
			case strings.HasSuffix(name, ".go") && name != genFileName:
				files[p] = true
			case name == "go.mod":
				goMods = append(goMods, p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	var sorted []string
	for f := range files {
		sorted = append(sorted, f)
	}
	sort.Strings(sorted)
	usedPreV1 := map[string]string{} // module name -> first file using it
	for _, f := range sorted {
		fs, imps, err := scanSource(f, fix)
		if err != nil {
			out = append(out, upFinding{File: rel(f), Rule: "parse", Severity: sevWarning, Message: "could not be parsed, skipped: " + err.Error()})
			continue
		}
		out = append(out, fs...)
		for _, ip := range imps {
			for prefix, name := range preV1 {
				if ip == prefix || strings.HasPrefix(ip, prefix+"/") {
					if _, ok := usedPreV1[name]; !ok {
						usedPreV1[name] = rel(f)
					}
				}
			}
		}
	}
	if len(usedPreV1) > 0 {
		var names []string
		for n := range usedPreV1 {
			names = append(names, n)
		}
		sort.Strings(names)
		out = append(out, upFinding{Rule: "pre-1.0", Severity: sevInfo, Message: "uses pre-1.0 modules whose API may change in a minor release: " + strings.Join(names, ", ") + " (see the Stability page of the Graft documentation; each change is in the changelog)"})
	}
	for _, m := range goMods {
		out = append(out, checkGoMod(m)...)
	}
	out = append(out, checkGenerated(dirs, fix)...)

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Rule < b.Rule
	})
	return out, nil
}

// ---- source

type edit struct {
	start, end int
	text       string
}

// scanSource finds rule matches in one file and, with fix, rewrites the safe
// ones. It returns the import paths the file uses.
func scanSource(path string, fix bool) ([]upFinding, []string, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, nil, err
	}
	aliases := map[string]string{} // local name -> import path
	var imps []string
	for _, im := range file.Imports {
		ip := strings.Trim(im.Path.Value, `"`)
		if ip != graftPath && !strings.HasPrefix(ip, graftPath+"/") {
			continue
		}
		imps = append(imps, ip)
		name := ip[strings.LastIndex(ip, "/")+1:]
		if im.Name != nil {
			if im.Name.Name == "_" || im.Name.Name == "." {
				continue
			}
			name = im.Name.Name
		}
		aliases[name] = ip
	}
	if len(aliases) == 0 {
		return nil, imps, nil
	}

	var findings []upFinding
	var edits []edit
	handled := map[*ast.SelectorExpr]bool{}
	match := func(sel *ast.SelectorExpr) (upRule, bool) {
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Obj != nil { // a local variable that shadows the import
			return upRule{}, false
		}
		ip, ok := aliases[id.Name]
		if !ok {
			return upRule{}, false
		}
		for _, r := range upgradeRules {
			if r.pkg != ip {
				continue
			}
			if (r.prefix && strings.HasPrefix(sel.Sel.Name, r.name)) || (!r.prefix && sel.Sel.Name == r.name) {
				return r, true
			}
		}
		return upRule{}, false
	}
	add := func(pos token.Pos, r upRule, fixable bool) *upFinding {
		p := fset.Position(pos)
		msg := r.msg
		if r.reshape != nil && !fixable {
			msg += " (this use is not a call with the old arguments, so it needs a manual change)"
		}
		findings = append(findings, upFinding{File: rel(path), Line: p.Line, Col: p.Column, Rule: r.id, Severity: r.severity, Message: msg, Fixable: fixable})
		return &findings[len(findings)-1]
	}
	// A whole package is flagged once per file (the web/ws rule), not per use.
	pkgFlagged := map[string]bool{}

	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				if r, ok := match(sel); ok && r.reshape != nil {
					handled[sel] = true
					text, ok := r.reshape(src, n, fset)
					f := add(n.Pos(), r, ok)
					if ok && fix {
						edits = append(edits, edit{fset.Position(n.Pos()).Offset, fset.Position(n.End()).Offset, text})
						f.Fixed = true
					}
				}
			}
		case *ast.SelectorExpr:
			if handled[n] {
				return true
			}
			r, ok := match(n)
			if !ok {
				return true
			}
			if r.prefix && r.name == "" { // package-wide rule
				if pkgFlagged[r.pkg] {
					return true
				}
				pkgFlagged[r.pkg] = true
			}
			fixable := r.to != ""
			f := add(n.Sel.Pos(), r, fixable)
			if fixable && fix {
				edits = append(edits, edit{fset.Position(n.Sel.Pos()).Offset, fset.Position(n.Sel.End()).Offset, r.to})
				f.Fixed = true
			}
		}
		return true
	})

	if fix && len(edits) > 0 {
		out, dropped := applyEdits(src, edits)
		out = dropUnusedImports(out, path, aliases)
		formatted, err := format.Source(out)
		if err != nil {
			return findings, imps, fmt.Errorf("the rewritten file does not parse (left unchanged): %w", err)
		}
		if !bytes.Equal(formatted, src) {
			if err := os.WriteFile(path, formatted, 0o644); err != nil {
				return findings, imps, err
			}
		}
		if dropped > 0 {
			findings = append(findings, upFinding{File: rel(path), Rule: "rerun", Severity: sevInfo, Message: fmt.Sprintf("%d overlapping rewrite(s) were left for the next run: run `graft upgrade --fix` again", dropped)})
		}
	}
	return findings, imps, nil
}

// applyEdits applies non-overlapping edits; an edit that starts inside an
// earlier one is dropped (and counted).
func applyEdits(src []byte, edits []edit) ([]byte, int) {
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var kept []edit
	dropped := 0
	for _, e := range edits {
		if len(kept) > 0 && e.start < kept[len(kept)-1].end {
			dropped++
			continue
		}
		kept = append(kept, e)
	}
	var b bytes.Buffer
	last := 0
	for _, e := range kept {
		b.Write(src[last:e.start])
		b.WriteString(e.text)
		last = e.end
	}
	b.Write(src[last:])
	return b.Bytes(), dropped
}

// dropUnusedImports removes a Graft import whose local name is no longer used
// after the rewrites (a reshaped call can remove the last use of a package).
func dropUnusedImports(src []byte, path string, aliases map[string]string) []byte {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return src
	}
	used := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				used[id.Name] = true
			}
		}
		return true
	})
	var cut []edit
	for _, im := range file.Imports {
		ip := strings.Trim(im.Path.Value, `"`)
		if ip != graftPath && !strings.HasPrefix(ip, graftPath+"/") {
			continue
		}
		name := ip[strings.LastIndex(ip, "/")+1:]
		if im.Name != nil {
			if im.Name.Name == "_" || im.Name.Name == "." {
				continue
			}
			name = im.Name.Name
		}
		if _, was := aliases[name]; was && !used[name] {
			start, end := fset.Position(im.Pos()).Offset, fset.Position(im.End()).Offset
			for end < len(src) && (src[end] == '\n' || src[end] == ' ' || src[end] == '\t') && src[end-1] != '\n' {
				end++
			}
			cut = append(cut, edit{start, end, ""})
		}
	}
	if len(cut) == 0 {
		return src
	}
	out, _ := applyEdits(src, cut)
	return out
}

// ---- go.mod

func checkGoMod(path string) []upFinding {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []upFinding
	var versions []string
	local := false
	inRequire, inReplace := false, false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if c := strings.Index(line, "//"); c >= 0 {
			line = strings.TrimSpace(line[:c])
		}
		switch {
		case line == "require (":
			inRequire = true
			continue
		case line == "replace (":
			inReplace = true
			continue
		case line == ")":
			inRequire, inReplace = false, false
			continue
		}
		f := strings.Fields(line)
		if inRequire || (len(f) > 0 && f[0] == "require") {
			if f[0] == "require" {
				f = f[1:]
			}
			if len(f) >= 2 && (f[0] == graftPath || strings.HasPrefix(f[0], graftPath+"/")) {
				versions = append(versions, f[1]+" "+strings.TrimPrefix(strings.TrimPrefix(f[0], graftPath), "/"))
			}
		}
		if inReplace || (len(f) > 0 && f[0] == "replace") {
			if f[0] == "replace" {
				f = f[1:]
			}
			if len(f) >= 3 && (f[0] == graftPath || strings.HasPrefix(f[0], graftPath+"/")) {
				local = true
			}
		}
	}
	if len(versions) == 0 {
		return nil
	}
	byVersion := map[string][]string{}
	for _, v := range versions {
		ver, name, _ := strings.Cut(v, " ")
		if name == "" {
			name = "graft" // the core module
		}
		byVersion[ver] = append(byVersion[ver], name)
	}
	var groups []string
	for ver, names := range byVersion {
		sort.Strings(names)
		groups = append(groups, ver+" ("+strings.Join(names, ", ")+")")
	}
	sort.Strings(groups)
	msg := "requires Graft " + strings.Join(groups, "; ")
	if local {
		msg += "; a replace points Graft at a local path (fine for a checkout, remove it to use released versions)"
	}
	out = append(out, upFinding{File: rel(path), Rule: "go.mod", Severity: sevInfo, Message: msg})
	return out
}

// ---- configuration

// ---- generated files

// checkGenerated runs the generator in check mode (or, with fix, in write mode)
// when the application has generated files, and reports files it would change.
func checkGenerated(dirs []string, fix bool) []upFinding {
	has := false
	for _, d := range dirs {
		root, err := filepath.Abs(strings.TrimSuffix(d, "/..."))
		if err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() && e.Name() == genFileName {
				has = true
			}
			return nil
		})
	}
	if !has {
		return nil
	}
	oldOut, oldErr := genOut, genErr
	var buf bytes.Buffer
	genOut, genErr = &buf, io.Discard
	defer func() { genOut, genErr = oldOut, oldErr }()

	var targets []string
	for _, d := range dirs {
		if !strings.HasSuffix(d, "/...") {
			d += "/..."
		}
		targets = append(targets, d)
	}
	if fix {
		if err := cmdGenerate(targets); err != nil {
			return []upFinding{{Rule: "generated", Severity: sevError, Message: "graft generate failed: " + firstLines(err.Error(), 6)}}
		}
		return nil
	}
	if err := cmdGenerate(append([]string{"--check"}, targets...)); err != nil {
		return []upFinding{{Rule: "generated", Severity: sevError, Fixable: true,
			Message: "generated files are out of date for this Graft (a stale file can reference helpers that no longer exist and fail to build): run `graft generate` (or graft upgrade --fix). " + firstLines(err.Error(), 6)}}
	}
	return nil
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = append(lines[:n], "...")
	}
	return strings.Join(lines, " | ")
}

// ---- report

// githubAnnotation renders a finding as a GitHub Actions workflow command
// (::error, ::warning or ::notice), so the run shows it with its severity.
func githubAnnotation(f upFinding) string {
	cmd := "notice"
	switch f.Severity {
	case sevError:
		cmd = "error"
	case sevWarning:
		cmd = "warning"
	}
	if f.Fixed {
		cmd = "notice"
	}
	var props []string
	if f.File != "" {
		props = append(props, "file="+ghEscape(f.File, true))
		if f.Line > 0 {
			props = append(props, fmt.Sprintf("line=%d", f.Line))
			if f.Col > 0 {
				props = append(props, fmt.Sprintf("col=%d", f.Col))
			}
		}
	}
	props = append(props, "title="+ghEscape("graft upgrade: "+f.Rule, true))
	msg := f.Message
	switch {
	case f.Fixed:
		msg += " [fixed]"
	case f.Fixable:
		msg += " [fixable with --fix]"
	}
	return "::" + cmd + " " + strings.Join(props, ",") + "::" + ghEscape(msg, false)
}

// ghEscape escapes a workflow command's message, or (prop) a property value.
func ghEscape(s string, prop bool) string {
	s = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
	if prop {
		s = strings.NewReplacer(":", "%3A", ",", "%2C").Replace(s)
	}
	return s
}

func reportUpgrade(w io.Writer, findings []upFinding, format_, failOn string, fix bool) error {
	count := map[string]int{}
	remaining := map[string]int{}
	fixed, fixable := 0, 0
	for _, f := range findings {
		count[f.Severity]++
		switch {
		case f.Fixed:
			fixed++
		case f.Fixable:
			fixable++
			remaining[f.Severity]++
		default:
			remaining[f.Severity]++
		}
	}
	if format_ == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"findings": findings, "fixed": fixed, "fixable": fixable})
	} else {
		for _, f := range findings {
			if format_ == "github" {
				fmt.Fprintln(w, githubAnnotation(f))
				continue
			}
			loc := f.File
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d:%d", f.File, f.Line, f.Col)
			}
			if loc != "" {
				loc += ": "
			}
			tag := ""
			switch {
			case f.Fixed:
				tag = " [fixed]"
			case f.Fixable:
				tag = " [fixable with --fix]"
			}
			fmt.Fprintf(w, "%s%s: %s%s\n", loc, f.Severity, f.Message, tag)
		}
		if len(findings) == 0 {
			fmt.Fprintln(w, "nothing to upgrade: no renamed, removed or unpromised API in use, and the generated files are current")
		} else {
			fmt.Fprintf(w, "\n%d error(s), %d warning(s), %d note(s)", count[sevError], count[sevWarning], count[sevInfo])
			switch {
			case fix && fixed > 0:
				fmt.Fprintf(w, "; %d fixed", fixed)
			case !fix && fixable > 0:
				fmt.Fprintf(w, "; %d fixable with --fix", fixable)
			}
			fmt.Fprintln(w)
		}
	}
	if (failOn == sevError && remaining[sevError] > 0) || (failOn == sevWarning && remaining[sevError]+remaining[sevWarning] > 0) {
		return exitError(1)
	}
	return nil
}
