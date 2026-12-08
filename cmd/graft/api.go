package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// cmdAPI implements `graft api snapshot|check|diff`: a record of a module's
// exported API, and a check that a change keeps it compatible.
//
//	graft api snapshot ./web                   print the exported API of the module
//	graft api snapshot ./web --out api/web.txt write it to a file (the baseline)
//	graft api check ./web --baseline api/web.txt
//	graft api diff old.txt new.txt
//	graft api unpromised . web db              list what is Experimental or Internal (unpromised.go)
//
// The surface is read from the source (no type checking), which is enough to
// see every way an exported declaration can be removed or changed. Removing or
// changing one is breaking; adding one is compatible, except that adding a method
// to an interface breaks everything that implements it.
func cmdAPI(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: graft api snapshot|check|diff|lint|unpromised ...")
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "snapshot":
		pos, flags, err := parseArgs(args, "out")
		if err != nil {
			return err
		}
		dir := "."
		if len(pos) > 0 {
			dir = pos[0]
		}
		snap, err := apiSnapshot(dir)
		if err != nil {
			return err
		}
		if out := flags["out"]; out != "" {
			if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
				return err
			}
			return os.WriteFile(out, []byte(snap), 0o644)
		}
		fmt.Print(snap)
		return nil
	case "check":
		pos, flags, err := parseArgs(args, "baseline")
		if err != nil {
			return err
		}
		if flags["baseline"] == "" {
			return fmt.Errorf("graft api check needs --baseline <file>")
		}
		dir := "."
		if len(pos) > 0 {
			dir = pos[0]
		}
		old, err := os.ReadFile(flags["baseline"])
		if err != nil {
			return err
		}
		cur, err := apiSnapshot(dir)
		if err != nil {
			return err
		}
		return reportAPI(string(old), cur, flags["baseline"])
	case "unpromised":
		return cmdAPIUnpromised(args)
	case "lint":
		dir := "."
		if len(args) > 0 {
			dir = args[0]
		}
		missing, err := apiLint(dir)
		if err != nil {
			return err
		}
		for _, m := range missing {
			fmt.Fprintln(os.Stderr, m)
		}
		if len(missing) > 0 {
			fmt.Fprintf(os.Stderr, "%d exported declaration(s) without a doc comment\n", len(missing))
			return exitError(1)
		}
		fmt.Println("every exported declaration is documented")
		return nil
	case "diff":
		if len(args) != 2 {
			return fmt.Errorf("usage: graft api diff old.txt new.txt")
		}
		a, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		return reportAPI(string(a), string(b), args[0])
	}
	return fmt.Errorf("unknown api command %q", sub)
}

func reportAPI(old, cur, baseline string) error {
	d := diffAPI(old, cur)
	for _, c := range d.compatible {
		fmt.Println("compatible:", c)
	}
	if len(d.breaking) == 0 {
		fmt.Printf("API is compatible with %s (%d addition(s))\n", baseline, len(d.compatible))
		return nil
	}
	for _, b := range d.breaking {
		fmt.Fprintln(os.Stderr, "BREAKING:", b)
	}
	fmt.Fprintf(os.Stderr, "%d incompatible change(s) against %s\n", len(d.breaking), baseline)
	return exitError(1)
}

// ---- snapshot

// apiSnapshot lists the exported API of every package under dir (a module root),
// one declaration per line, sorted. Packages named main, internal packages,
// test files and testdata are left out.
func apiSnapshot(dir string) (string, error) {
	pkgs, err := modulePackages(dir)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, p := range pkgs {
		lines, err := packageAPI(p.dir)
		if err != nil {
			return "", err
		}
		if lines == nil {
			continue
		}
		fmt.Fprintf(&out, "pkg %s\n", p.importPath)
		for _, l := range lines {
			fmt.Fprintf(&out, "%s\n", l)
		}
		out.WriteString("\n")
	}
	return out.String(), nil
}

// modPkg is one package directory of a module and its import path.
type modPkg struct{ dir, importPath string }

// modulePackages lists the package directories of the module rooted at dir,
// sorted, leaving out internal packages, testdata, vendor, hidden directories and
// nested modules (they have their own snapshot).
func modulePackages(dir string) ([]modPkg, error) {
	root := mustAbs(dir)
	modPath, err := importPathFor(root)
	if err != nil {
		return nil, err
	}
	var dirs []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if p != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "internal" || name == "vendor") {
			return fs.SkipDir
		}
		if p != root {
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return fs.SkipDir // a nested module has its own snapshot
			}
		}
		if hasGoFiles(p) {
			dirs = append(dirs, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(dirs)
	out := make([]modPkg, len(dirs))
	for i, p := range dirs {
		rel, _ := filepath.Rel(root, p)
		imp := modPath
		if rel != "." {
			imp += "/" + filepath.ToSlash(rel)
		}
		out[i] = modPkg{p, imp}
	}
	return out, nil
}

func mustAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

// packageAPI returns the exported declarations of one package directory, or nil
// for a main package.
func packageAPI(dir string) ([]string, error) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool {
		return strings.HasSuffix(fi.Name(), ".go") && !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	for name, pkg := range pkgs {
		if name != "main" && pkgExcluded(pkg) {
			return nil, nil
		}
	}
	seen := map[string]bool{}
	var lines []string
	add := func(l string) {
		if !seen[l] {
			seen[l] = true
			lines = append(lines, l)
		}
	}
	for name, pkg := range pkgs {
		if name == "main" {
			return nil, nil
		}
		skip := excludedTypes(pkg)
		for _, f := range pkg.Files {
			for _, d := range f.Decls {
				switch d := d.(type) {
				case *ast.FuncDecl:
					funcAPI(fset, d, skip, add)
				case *ast.GenDecl:
					genAPI(fset, d, skip, add)
				}
			}
		}
	}
	sort.Strings(lines)
	return lines, nil
}

// Declarations whose doc comment has a paragraph starting "Internal:" (exported
// only for generated code or sibling modules) or "Experimental:" (not yet settled)
// are outside the compatibility promise and left out of the snapshot.
func excluded(docs ...*ast.CommentGroup) bool {
	for _, g := range docs {
		if g == nil {
			continue
		}
		for _, line := range strings.Split(g.Text(), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "Internal:") || strings.HasPrefix(line, "Experimental:") {
				return true
			}
		}
	}
	return false
}

// pkgExcluded reports whether the package's own doc comment marks the whole
// package Internal or Experimental.
func pkgExcluded(pkg *ast.Package) bool {
	for _, f := range pkg.Files {
		if excluded(f.Doc) {
			return true
		}
	}
	return false
}

// excludedTypes names the types a package declares as Internal or Experimental,
// so that their methods and fields are left out too.
func excludedTypes(pkg *ast.Package) map[string]bool {
	out := map[string]bool{}
	for _, f := range pkg.Files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, s := range gd.Specs {
				ts := s.(*ast.TypeSpec)
				var group *ast.CommentGroup
				if len(gd.Specs) == 1 {
					group = gd.Doc
				}
				if excluded(ts.Doc, group) {
					out[ts.Name.Name] = true
				}
			}
		}
	}
	return out
}

func expr(fset *token.FileSet, e ast.Node) string {
	if e == nil {
		return ""
	}
	var b bytes.Buffer
	_ = printer.Fprint(&b, fset, e)
	return strings.Join(strings.Fields(b.String()), " ")
}

func fieldList(fset *token.FileSet, fl *ast.FieldList) string {
	if fl == nil {
		return ""
	}
	var parts []string
	for _, f := range fl.List {
		t := expr(fset, f.Type)
		if len(f.Names) == 0 {
			parts = append(parts, t)
			continue
		}
		names := make([]string, len(f.Names))
		for i, n := range f.Names {
			names[i] = n.Name
		}
		parts = append(parts, strings.Join(names, ", ")+" "+t)
	}
	return strings.Join(parts, ", ")
}

func typeParams(fset *token.FileSet, tp *ast.FieldList) string {
	if tp == nil || len(tp.List) == 0 {
		return ""
	}
	return "[" + fieldList(fset, tp) + "]"
}

func signature(fset *token.FileSet, ft *ast.FuncType) string {
	s := "(" + fieldList(fset, ft.Params) + ")"
	if ft.Results != nil && len(ft.Results.List) > 0 {
		r := fieldList(fset, ft.Results)
		if len(ft.Results.List) > 1 || len(ft.Results.List[0].Names) > 0 {
			r = "(" + r + ")"
		}
		s += " " + r
	}
	return s
}

func funcAPI(fset *token.FileSet, d *ast.FuncDecl, skip map[string]bool, add func(string)) {
	if !d.Name.IsExported() || excluded(d.Doc) {
		return
	}
	if d.Recv == nil {
		add("func " + d.Name.Name + typeParams(fset, d.Type.TypeParams) + signature(fset, d.Type))
		return
	}
	recv := expr(fset, d.Recv.List[0].Type)
	base := strings.TrimPrefix(strings.SplitN(strings.TrimPrefix(recv, "*"), "[", 2)[0], "*")
	if !ast.IsExported(base) || skip[base] {
		return
	}
	add("method (" + recv + ") " + d.Name.Name + signature(fset, d.Type))
}

func genAPI(fset *token.FileSet, d *ast.GenDecl, skip map[string]bool, add func(string)) {
	switch d.Tok {
	case token.TYPE:
		for _, s := range d.Specs {
			ts := s.(*ast.TypeSpec)
			if !ts.Name.IsExported() || skip[ts.Name.Name] {
				continue
			}
			name := ts.Name.Name + typeParams(fset, ts.TypeParams)
			switch t := ts.Type.(type) {
			case *ast.StructType:
				add("type " + name + " struct")
				for _, f := range t.Fields.List {
					tag := ""
					if f.Tag != nil {
						tag = " " + f.Tag.Value
					}
					if len(f.Names) == 0 { // embedded
						if base := embeddedBase(f.Type); ast.IsExported(base) {
							add("embed " + ts.Name.Name + " " + expr(fset, f.Type))
						}
						continue
					}
					if excluded(f.Doc) { // a field marked on its own is outside the promise (see unpromised.txt)
						continue
					}
					for _, n := range f.Names {
						if n.IsExported() {
							add("field " + ts.Name.Name + "." + n.Name + " " + expr(fset, f.Type) + tag)
						}
					}
				}
			case *ast.InterfaceType:
				add("type " + name + " interface")
				for _, m := range t.Methods.List {
					if len(m.Names) == 0 {
						add("iembed " + ts.Name.Name + " " + expr(fset, m.Type))
						continue
					}
					if ft, ok := m.Type.(*ast.FuncType); ok && m.Names[0].IsExported() {
						add("imethod " + ts.Name.Name + "." + m.Names[0].Name + signature(fset, ft))
					} else if !m.Names[0].IsExported() {
						add("iunexported " + ts.Name.Name) // only this package can implement it
					}
				}
			default:
				eq := " "
				if ts.Assign.IsValid() {
					eq = " = "
				}
				add("type " + name + eq + expr(fset, ts.Type))
			}
		}
	case token.CONST, token.VAR:
		kind := strings.ToLower(d.Tok.String())
		var lastType string
		for _, s := range d.Specs {
			vs := s.(*ast.ValueSpec)
			if excluded(vs.Doc, d.Doc) {
				continue
			}
			typ := lastType
			if vs.Type != nil {
				typ = expr(fset, vs.Type)
				lastType = typ
			} else if len(vs.Values) > 0 {
				lastType = ""
				typ = ""
			}
			for i, n := range vs.Names {
				if !n.IsExported() {
					continue
				}
				line := kind + " " + n.Name
				if typ != "" {
					line += " " + typ
				}
				if d.Tok == token.CONST && i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
						line += " = " + lit.Value
					}
				}
				add(line)
			}
		}
	}
}

func embeddedBase(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return embeddedBase(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return embeddedBase(t.X)
	case *ast.IndexListExpr:
		return embeddedBase(t.X)
	}
	return ""
}

// ---- diff

type apiDiff struct{ breaking, compatible []string }

// apiKey identifies the declaration a snapshot line is about, so that a changed
// signature reads as a change and not as a removal plus an addition.
func apiKey(line string) string {
	f := strings.Fields(line)
	if len(f) == 0 {
		return line
	}
	switch f[0] {
	case "func":
		return "func " + strings.SplitN(strings.SplitN(f[1], "(", 2)[0], "[", 2)[0]
	case "method":
		// method (*T) Name(...) ...: key on the receiver base type and the name
		rest := strings.TrimPrefix(line, "method ")
		recv, after, _ := strings.Cut(rest, ") ")
		name := strings.SplitN(after, "(", 2)[0]
		return "method " + recv + ") " + name
	case "field", "imethod":
		return f[0] + " " + f[1]
	case "embed", "iembed":
		return f[0] + " " + f[1] + " " + f[2]
	case "type":
		return "type " + strings.SplitN(strings.SplitN(f[1], "[", 2)[0], "=", 2)[0]
	case "const", "var":
		return f[0] + " " + f[1]
	}
	return line
}

func parseSnapshot(s string) map[string]string {
	out := map[string]string{}
	pkg := ""
	for _, line := range strings.Split(s, "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, "pkg "):
			pkg = strings.TrimPrefix(line, "pkg ")
		default:
			out[pkg+"\t"+apiKey(line)] = line
		}
	}
	return out
}

func diffAPI(oldSnap, newSnap string) apiDiff {
	oldM, newM := parseSnapshot(oldSnap), parseSnapshot(newSnap)
	var d apiDiff
	keys := func(m map[string]string) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	for _, k := range keys(oldM) {
		pkg, _, _ := strings.Cut(k, "\t")
		short := shortPkg(pkg)
		cur, ok := newM[k]
		switch {
		case !ok:
			d.breaking = append(d.breaking, fmt.Sprintf("%s: removed: %s", short, oldM[k]))
		case cur != oldM[k]:
			d.breaking = append(d.breaking, fmt.Sprintf("%s: changed:\n      was: %s\n      now: %s", short, oldM[k], cur))
		}
	}
	for _, k := range keys(newM) {
		if _, ok := oldM[k]; ok {
			continue
		}
		pkg, _, _ := strings.Cut(k, "\t")
		line := newM[k]
		if strings.HasPrefix(line, "imethod ") || strings.HasPrefix(line, "iembed ") {
			d.breaking = append(d.breaking, fmt.Sprintf("%s: added to an interface (breaks its implementers): %s", shortPkg(pkg), line))
			continue
		}
		d.compatible = append(d.compatible, fmt.Sprintf("%s: added: %s", shortPkg(pkg), line))
	}
	return d
}

func shortPkg(p string) string {
	if i := strings.Index(p, "/graft"); i >= 0 {
		return strings.TrimPrefix(p[i+len("/graft"):], "/")
	}
	return p
}

// apiLint reports exported declarations that have no doc comment: the API
// reference is generated from them, so an undocumented symbol is a hole in it.
// Fields and the methods that only satisfy an interface (Error, String, Fields,
// ServeHTTP...) are not required to carry one.
func apiLint(dir string) ([]string, error) {
	root := mustAbs(dir)
	var missing []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if p != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "internal" || name == "vendor") {
			return fs.SkipDir
		}
		if p != root {
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return fs.SkipDir
			}
		}
		if !hasGoFiles(p) {
			return nil
		}
		fset := token.NewFileSet()
		pkgs, err := parser.ParseDir(fset, p, func(fi fs.FileInfo) bool {
			return strings.HasSuffix(fi.Name(), ".go") && !strings.HasSuffix(fi.Name(), "_test.go")
		}, parser.ParseComments)
		if err != nil {
			return err
		}
		for pname, pkg := range pkgs {
			if pname == "main" || pkgExcluded(pkg) {
				continue
			}
			skip := excludedTypes(pkg)
			for fname, f := range pkg.Files {
				rel, _ := filepath.Rel(root, fname)
				report := func(pos token.Pos, what string) {
					missing = append(missing, fmt.Sprintf("%s:%d: exported %s has no doc comment", rel, fset.Position(pos).Line, what))
				}
				for _, decl := range f.Decls {
					switch d := decl.(type) {
					case *ast.FuncDecl:
						if !d.Name.IsExported() || d.Doc != nil || excluded(d.Doc) {
							continue
						}
						if d.Recv != nil {
							base := strings.TrimPrefix(strings.SplitN(strings.TrimPrefix(expr(fset, d.Recv.List[0].Type), "*"), "[", 2)[0], "*")
							if !ast.IsExported(base) || skip[base] || interfaceMethod[d.Name.Name] {
								continue
							}
							report(d.Pos(), "method "+base+"."+d.Name.Name)
							continue
						}
						report(d.Pos(), "function "+d.Name.Name)
					case *ast.GenDecl:
						if d.Tok == token.IMPORT {
							continue
						}
						for _, s := range d.Specs {
							switch s := s.(type) {
							case *ast.TypeSpec:
								if s.Name.IsExported() && !skip[s.Name.Name] && s.Doc == nil && !(len(d.Specs) == 1 && d.Doc != nil) {
									report(s.Pos(), "type "+s.Name.Name)
								}
							case *ast.ValueSpec:
								if excluded(s.Doc, d.Doc) || s.Doc != nil || s.Comment != nil || d.Doc != nil {
									continue
								}
								for _, n := range s.Names {
									if n.IsExported() {
										report(n.Pos(), strings.ToLower(d.Tok.String())+" "+n.Name)
									}
								}
							}
						}
					}
				}
			}
		}
		return nil
	})
	sort.Strings(missing)
	return missing, err
}

// interfaceMethod names methods whose contract is an interface's, documented there.
var interfaceMethod = map[string]bool{
	"Error": true, "String": true, "Unwrap": true, "Is": true, "Fields": true, "Validate": true, "ServeHTTP": true,
	"Start": true, "Stop": true, "Run": true, "HealthName": true, "HealthCheck": true, "Metrics": true, "Respond": true,
	"Authorize": true, "Authenticate": true, "Execute": true, "Write": true, "Read": true, "Close": true, "Flush": true,
	"Unwrap_": true, "WriteHeader": true, "Header": true,
}
