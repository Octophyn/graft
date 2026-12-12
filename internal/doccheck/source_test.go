package doccheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// modulePath is the import path of the root module; every other Graft
// module's path is this plus its directory.
const modulePath = "github.com/Octophyn/graft"

// unpublished are workspace modules that are not shipped to users.
var unpublished = map[string]bool{"bench": true, "e2e": true, "integration": true}

// root is the repository root (this package is internal/doccheck).
func root(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.work")); err != nil {
		t.Fatalf("repository root not found at %s: %v", dir, err)
	}
	return dir
}

// modules returns the directory of every published module, relative to the
// root ("." for the core), sorted.
func modules(t *testing.T) []string {
	t.Helper()
	base := root(t)
	var out []string
	err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p != base && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.Name() != "go.mod" {
			return nil
		}
		rel, _ := filepath.Rel(base, filepath.Dir(p))
		rel = filepath.ToSlash(rel)
		if unpublished[strings.Split(rel, "/")[0]] {
			return nil
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// pkg is one parsed Go package (non-test files only).
type pkg struct {
	dir   string // relative to the root
	name  string
	files []*ast.File
	fset  *token.FileSet
	docs  map[string]string // field name -> doc, see fieldDocs
}

var (
	pkgMu    sync.Mutex
	pkgCache = map[string]*pkg{}
)

// parseDir parses the non-test Go files of dir (relative to the root); nil
// when it holds none.
func parseDir(t *testing.T, dir string) *pkg {
	t.Helper()
	pkgMu.Lock()
	defer pkgMu.Unlock()
	if p, ok := pkgCache[dir]; ok {
		return p
	}
	fset := token.NewFileSet()
	entries, err := os.ReadDir(filepath.Join(root(t), dir))
	if err != nil {
		pkgCache[dir] = nil
		return nil
	}
	var p *pkg
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root(t), dir, n), nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s/%s: %v", dir, n, err)
		}
		if f.Name.Name == "main" || f.Name.Name == "documentation" {
			continue
		}
		if p == nil {
			p = &pkg{dir: dir, name: f.Name.Name, fset: fset}
		}
		if f.Name.Name == p.name {
			p.files = append(p.files, f)
		}
	}
	pkgCache[dir] = p
	return p
}

// packages returns every package of the published modules, excluding
// internal/ and testdata directories.
func packages(t *testing.T) []*pkg {
	t.Helper()
	base := root(t)
	mods := map[string]bool{}
	for _, m := range modules(t) {
		mods[m] = true
	}
	var out []*pkg
	err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(base, p)
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if p != base && (strings.HasPrefix(name, ".") || name == "testdata" || name == "internal" || name == "templates" || name == "node_modules") {
			return filepath.SkipDir
		}
		if rel != "." && unpublished[strings.Split(rel, "/")[0]] {
			return filepath.SkipDir
		}
		if rel == "cmd" || strings.HasPrefix(rel, "cmd/") || rel == "scripts" || rel == "api" || rel == "bin" {
			return filepath.SkipDir
		}
		if pk := parseDir(t, rel); pk != nil {
			out = append(out, pk)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// dirOfImport maps a Graft import path to its directory, or "" for any other.
func dirOfImport(path string) string {
	switch {
	case path == modulePath:
		return "."
	case strings.HasPrefix(path, modulePath+"/"):
		return strings.TrimPrefix(path, modulePath+"/")
	}
	return ""
}

// typeSpec finds the declaration of a type in a package, with its doc.
func (p *pkg) typeSpec(name string) (*ast.TypeSpec, *ast.File) {
	for _, f := range p.files {
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, s := range g.Specs {
				if ts := s.(*ast.TypeSpec); ts.Name.Name == name {
					return ts, f
				}
			}
		}
	}
	return nil, nil
}

// exported lists the exported names a page may refer to in a package: its
// top-level declarations, and "Type.Member" for the methods and fields of its
// types.
func (p *pkg) exported() map[string]bool {
	out := map[string]bool{}
	for _, f := range p.files {
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					out[d.Name.Name] = true
					continue
				}
				if r := recvName(d.Recv.List[0].Type); r != "" {
					out[r+"."+d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						out[s.Name.Name] = true
						addMembers(out, s.Name.Name, s.Type)
					case *ast.ValueSpec:
						for _, n := range s.Names {
							out[n.Name] = true
						}
					}
				}
			}
		}
	}
	return out
}

func addMembers(out map[string]bool, typ string, e ast.Expr) {
	switch e := e.(type) {
	case *ast.StructType:
		for _, f := range e.Fields.List {
			for _, n := range f.Names {
				out[typ+"."+n.Name] = true
			}
			if len(f.Names) == 0 { // embedded: its name is the type's
				if n := recvName(f.Type); n != "" {
					out[typ+"."+n] = true
				}
			}
		}
	case *ast.InterfaceType:
		for _, m := range e.Methods.List {
			for _, n := range m.Names {
				out[typ+"."+n.Name] = true
			}
		}
	}
}

func recvName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return recvName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return recvName(e.X)
	case *ast.IndexListExpr:
		return recvName(e.X)
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

// imports maps the local names of a file's imports to their paths.
func imports(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, im := range f.Imports {
		path := strings.Trim(im.Path.Value, `"`)
		name := path[strings.LastIndex(path, "/")+1:]
		if im.Name != nil {
			name = im.Name.Name
		}
		out[name] = path
	}
	return out
}
