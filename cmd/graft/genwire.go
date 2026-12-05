package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"
)

const (
	graftImportPath = "github.com/Octophyn/graft"
	diImportPath    = graftImportPath + "/di"
)

// site is one place a package declares wiring: graft.Provide(ctor),
// graft.ProvideAs[I](ctor), graft.ProvideConfig[T](...), graft.Supply(v) or
// graft.Invoke(fn).
type site struct {
	pos   token.Position
	file  *ast.File
	pkg   *genPkg
	kind  string   // provide, config, supply, invoke
	arg   ast.Expr // constructor, supplied value or invoked function
	extra []ast.Expr
	adapt bool // may get a typed adapter (graft.Provide / ProvideAs)
}

// wireFn is a constructor (or invoked function) whose signature is visible.
type wireFn struct {
	name string
	decl *ast.FuncDecl // nil for a function literal
	typ  *ast.FuncType
	file *ast.File
	pkg  *genPkg
}

// scanWiring records the wiring declarations of a package and the top-level
// functions they may refer to.
func (p *genPkg) scanWiring() {
	p.funcs = map[string]*wireFn{}
	for i, f := range p.files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
				p.funcs[fd.Name.Name] = &wireFn{name: fd.Name.Name, decl: fd, typ: fd.Type, file: f, pkg: p}
			}
		}
		graft := p.graftName[i]
		if graft == "" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name, idx := wireCallee(call.Fun, graft)
			if name == "" {
				return true
			}
			pos := func(e ast.Node) token.Position { return p.fset.Position(e.Pos()) }
			switch name {
			case "Provide", "ProvideTransient":
				for _, a := range call.Args {
					p.sites = append(p.sites, &site{pos: pos(a), file: f, pkg: p, kind: "provide", arg: a, adapt: true})
				}
			case "ProvideAs":
				if len(call.Args) == 1 {
					p.sites = append(p.sites, &site{pos: pos(call), file: f, pkg: p, kind: "provide", arg: call.Args[0], extra: []ast.Expr{idx}, adapt: true})
				}
			case "ProvideConfig":
				p.sites = append(p.sites, &site{pos: pos(call), file: f, pkg: p, kind: "config", extra: []ast.Expr{idx}})
			case "Supply":
				for _, a := range call.Args {
					p.sites = append(p.sites, &site{pos: pos(a), file: f, pkg: p, kind: "supply", arg: a})
				}
			case "Invoke":
				for _, a := range call.Args {
					p.sites = append(p.sites, &site{pos: pos(a), file: f, pkg: p, kind: "invoke", arg: a})
				}
			}
			return true
		})
	}
}

// wireCallee recognises graft.X(...) and graft.X[T](...), returning X and T.
func wireCallee(fun ast.Expr, graft string) (string, ast.Expr) {
	var idx ast.Expr
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun, idx = ix.X, ix.Index
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return "", nil
	}
	if id, ok := sel.X.(*ast.Ident); !ok || id.Name != graft {
		return "", nil
	}
	switch sel.Sel.Name {
	case "Provide", "ProvideTransient", "Supply", "Invoke":
		if idx != nil {
			return "", nil
		}
	case "ProvideAs", "ProvideConfig":
		if idx == nil {
			return "", nil
		}
	default:
		return "", nil
	}
	return sel.Sel.Name, idx
}

// ---- type keys

var builtinTypes = map[string]bool{
	"bool": true, "string": true, "int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true, "uintptr": true,
	"float32": true, "float64": true, "complex64": true, "complex128": true, "byte": true, "rune": true,
	"error": true, "any": true,
}

// wireGraph resolves wiring sites across every analysed package.
type wireGraph struct {
	pkgs    map[string]*genPkg // by import path
	lenient bool               // some declaration could not be understood: do not report missing providers
}

// typeKey turns a type expression into a comparable "importpath.Name" key. ok is
// false when it cannot be resolved (a type from an unknown import, generics...).
func (g *wireGraph) typeKey(p *genPkg, f *ast.File, e ast.Expr) (string, bool) {
	switch t := e.(type) {
	case *ast.Ident:
		if builtinTypes[t.Name] {
			return t.Name, true
		}
		if _, ok := p.types[t.Name]; ok {
			return p.importPath + "." + t.Name, true
		}
	case *ast.StarExpr:
		k, ok := g.typeKey(p, f, t.X)
		return "*" + k, ok
	case *ast.ParenExpr:
		return g.typeKey(p, f, t.X)
	case *ast.ArrayType:
		if t.Len == nil {
			k, ok := g.typeKey(p, f, t.Elt)
			return "[]" + k, ok
		}
	case *ast.MapType:
		k, ok1 := g.typeKey(p, f, t.Key)
		v, ok2 := g.typeKey(p, f, t.Value)
		return "map[" + k + "]" + v, ok1 && ok2
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok {
			if ip := g.importOf(f, id.Name); ip != "" {
				return ip + "." + t.Sel.Name, true
			}
		}
	}
	return "", false
}

// importOf returns the import path a file's identifier refers to, or "".
func (g *wireGraph) importOf(f *ast.File, ident string) string {
	for _, imp := range f.Imports {
		ip, _ := strconv.Unquote(imp.Path.Value)
		if imp.Name != nil {
			if imp.Name.Name == ident {
				return ip
			}
			continue
		}
		if dep := g.pkgs[ip]; dep != nil {
			if dep.name == ident {
				return ip
			}
		} else if guessPkgName(ip) == ident {
			return ip
		}
	}
	return ""
}

func guessPkgName(importPath string) string {
	base := path.Base(importPath)
	if len(base) > 1 && base[0] == 'v' && strings.Trim(base[1:], "0123456789") == "" {
		base = path.Base(path.Dir(importPath))
	}
	return base
}

// isAppType reports whether key names a type declared in an analysed package,
// which only the application itself can provide.
func (g *wireGraph) isAppType(key string) bool {
	key = strings.TrimPrefix(key, "*")
	i := strings.LastIndex(key, ".")
	if i < 0 {
		return false
	}
	dep := g.pkgs[key[:i]]
	if dep == nil {
		return false
	}
	_, ok := dep.types[key[i+1:]]
	return ok
}

// resolve finds the function a constructor or invoke argument refers to.
// known is false when its signature cannot be seen (a call, a method value...).
func (g *wireGraph) resolve(s *site) (fn *wireFn, known bool) {
	switch a := s.arg.(type) {
	case *ast.FuncLit:
		return &wireFn{name: "func literal", typ: a.Type, file: s.file, pkg: s.pkg}, true
	case *ast.Ident:
		if fn := s.pkg.funcs[a.Name]; fn != nil && fn.typ.TypeParams == nil {
			return fn, true
		}
	case *ast.SelectorExpr:
		if id, ok := a.X.(*ast.Ident); ok {
			if ip := g.importOf(s.file, id.Name); ip != "" {
				dep := g.pkgs[ip]
				if dep == nil {
					return nil, true // a library function: it cannot provide the app's own types
				}
				if fn := dep.funcs[a.Sel.Name]; fn != nil && fn.typ.TypeParams == nil {
					return fn, true
				}
			}
		}
	}
	return nil, false
}

// isInjectionWrapper reports whether a parameter type is one of the di package's
// wrappers (di.Optional[T], di.All[T], di.Named[T], di.Lazy[T], di.Factory[T]), which are
// resolved by the container and may legitimately have no provider of T.
func (g *wireGraph) isInjectionWrapper(fn *wireFn, e ast.Expr) bool {
	ix, ok := e.(*ast.IndexExpr)
	if !ok {
		return false
	}
	sel, ok := ix.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Optional", "All", "Named", "Lazy", "Factory":
	default:
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && g.importOf(fn.file, id.Name) == diImportPath
}

// signature returns the dependency keys and the result key of fn.
func (g *wireGraph) signature(fn *wireFn) (requires []string, result string, ok bool) {
	ok = true
	for _, f := range fn.typ.Params.List {
		if _, variadic := f.Type.(*ast.Ellipsis); variadic {
			return nil, "", false
		}
		if g.isInjectionWrapper(fn, f.Type) {
			continue // di.Optional/All/Named/Lazy/Factory never need exactly one provider
		}
		k, kok := g.typeKey(fn.pkg, fn.file, f.Type)
		n := max(len(f.Names), 1)
		for range n {
			requires = append(requires, k)
		}
		ok = ok && kok
	}
	if r := fn.typ.Results; r != nil && len(r.List) > 0 {
		result, _ = g.typeKey(fn.pkg, fn.file, r.List[0].Type)
	}
	return requires, result, ok
}

type provision struct {
	site *site
	fn   *wireFn
	name string
}

// check validates the wiring that is visible in the source and returns errors
// (a dependency on an application type nothing provides, a cycle) and warnings
// (a type provided twice, which is fine when the providers are alternatives).
func (g *wireGraph) check(pkgs []*genPkg) (errs, warns []string) {
	provided := map[string][]provision{}
	type need struct {
		site *site
		fn   *wireFn
		keys []string
	}
	var needs []need
	edges := map[string][]string{} // provided key -> keys its constructor needs

	for _, p := range pkgs {
		for _, s := range p.sites {
			switch s.kind {
			case "config":
				if k, ok := g.typeKey(p, s.file, s.extra[0]); ok {
					provided[k] = append(provided[k], provision{site: s, name: "ProvideConfig"})
				}
			case "supply":
				if k, ok := g.supplyKey(p, s); ok {
					provided[k] = append(provided[k], provision{site: s, name: "Supply"})
				} else {
					g.lenient = true
				}
			case "provide", "invoke":
				fn, known := g.resolve(s)
				if !known {
					g.lenient = true
					continue
				}
				if fn == nil {
					continue
				}
				req, result, _ := g.signature(fn)
				if s.kind == "provide" && result == "" {
					g.lenient = true // it provides a type we cannot name
				}
				needs = append(needs, need{site: s, fn: fn, keys: req})
				if s.kind != "provide" {
					continue
				}
				keys := []string{}
				if result != "" {
					keys = append(keys, result)
				}
				for _, e := range s.extra {
					if k, ok := g.typeKey(p, s.file, e); ok {
						keys = append(keys, k)
					}
				}
				for _, k := range keys {
					provided[k] = append(provided[k], provision{site: s, fn: fn, name: fn.name})
					edges[k] = append(edges[k], req...)
				}
			}
		}
	}

	var keys []string
	for k := range provided {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if ps := provided[k]; len(ps) > 1 {
			var where []string
			for _, pr := range ps {
				where = append(where, fmt.Sprintf("%s (%s)", rel(pr.site.pos.Filename)+":"+strconv.Itoa(pr.site.pos.Line), pr.name))
			}
			warns = append(warns, fmt.Sprintf("%s is provided %d times: %s (an error at startup unless only one is installed)", displayKey(k), len(ps), strings.Join(where, ", ")))
		}
	}

	if !g.lenient {
		for _, n := range needs {
			for _, k := range n.keys {
				if k != "" && g.isAppType(k) && len(provided[k]) == 0 {
					what := "constructor " + n.fn.name
					if n.site.kind == "invoke" {
						what = "invoked function " + n.fn.name
					}
					errs = append(errs, fmt.Sprintf("%s:%d:%d: %s needs %s, which no module provides",
						rel(n.site.pos.Filename), n.site.pos.Line, n.site.pos.Column, what, displayKey(k)))
				}
			}
		}
	}

	// Cycles among provided application types.
	state := map[string]int{}
	var stack []string
	reported := map[string]bool{}
	var visit func(k string)
	visit = func(k string) {
		switch state[k] {
		case 2:
			return
		case 1:
			i := len(stack) - 1
			for i >= 0 && stack[i] != k {
				i--
			}
			cyc := append(append([]string{}, stack[i:]...), k)
			id := strings.Join(cyc, ">")
			if !reported[id] {
				reported[id] = true
				disp := make([]string, len(cyc))
				for j, c := range cyc {
					disp[j] = displayKey(c)
				}
				pr := provided[k][0]
				errs = append(errs, fmt.Sprintf("%s:%d:%d: dependency cycle: %s",
					rel(pr.site.pos.Filename), pr.site.pos.Line, pr.site.pos.Column, strings.Join(disp, " -> ")))
			}
			return
		}
		state[k] = 1
		stack = append(stack, k)
		for _, d := range edges[k] {
			if d != "" && g.isAppType(d) && len(provided[d]) > 0 {
				visit(d)
			}
		}
		stack = stack[:len(stack)-1]
		state[k] = 2
	}
	for _, k := range keys {
		if g.isAppType(k) {
			visit(k)
		}
	}
	sort.Strings(errs)
	return errs, warns
}

func displayKey(k string) string {
	star := strings.HasPrefix(k, "*")
	k = strings.TrimPrefix(k, "*")
	if i := strings.LastIndex(k, "/"); i >= 0 {
		k = k[i+1:]
	}
	if star {
		return "*" + k
	}
	return k
}

// supplyKey infers the type of a supplied value from its syntax.
func (g *wireGraph) supplyKey(p *genPkg, s *site) (string, bool) {
	e := s.arg
	star := ""
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		star, e = "*", u.X
	}
	if cl, ok := e.(*ast.CompositeLit); ok && cl.Type != nil {
		if k, ok := g.typeKey(p, s.file, cl.Type); ok {
			return star + k, true
		}
	}
	return "", false
}

// ---- typed adapters

// adapters emits di.RegisterCtor for the package's own top-level constructors
// that are registered with graft.Provide or graft.ProvideAs, and returns the
// import lines the emitted code needs.
func (p *genPkg) adapters(g *wireGraph) (stmts []string, imports map[string]string) {
	imports = map[string]string{}
	reserved := map[string]string{"web": webImportPath, "di": diImportPath, "http": "net/http", "strconv": "strconv", "time": "time", "utf8": "unicode/utf8"}
	used := map[string]string{}
	done := map[string]bool{}
	for _, s := range p.sites {
		if !s.adapt || s.pkg != p {
			continue
		}
		id, ok := s.arg.(*ast.Ident)
		if !ok || done[id.Name] {
			continue
		}
		fn := p.funcs[id.Name]
		if fn == nil || fn.typ.TypeParams != nil {
			continue
		}
		done[id.Name] = true
		stmt, imps, why := p.adapter(g, fn)
		if why != "" {
			continue
		}
		conflict := false
		for alias, ip := range imps {
			if (reserved[alias] != "" && reserved[alias] != ip) || (used[alias] != "" && used[alias] != ip) {
				conflict = true
			}
		}
		if conflict {
			p.warnings = append(p.warnings, fmt.Sprintf("%s keeps reflective construction: its parameter types use an import name that clashes in the generated file", fn.name))
			continue
		}
		for alias, ip := range imps {
			used[alias] = ip
			imports[alias] = ip
		}
		stmts = append(stmts, stmt)
	}
	sort.Strings(stmts)
	return stmts, imports
}

func (p *genPkg) adapter(g *wireGraph, fn *wireFn) (stmt string, imports map[string]string, why string) {
	t := fn.typ
	if t.Results == nil || len(t.Results.List) == 0 {
		return "", nil, "no result"
	}
	nres := 0
	for _, r := range t.Results.List {
		nres += max(len(r.Names), 1)
	}
	if nres > 2 {
		return "", nil, "too many results"
	}
	if nres == 2 {
		id, ok := t.Results.List[len(t.Results.List)-1].Type.(*ast.Ident)
		if !ok || id.Name != "error" {
			return "", nil, "second result is not error"
		}
	}
	imports = map[string]string{}
	var params []string
	for _, f := range t.Params.List {
		if _, variadic := f.Type.(*ast.Ellipsis); variadic {
			return "", nil, "variadic"
		}
		if !p.nameable(g, fn.file, f.Type, imports) {
			return "", nil, "unnameable parameter type"
		}
		src := p.src(f.Type)
		for range max(len(f.Names), 1) {
			params = append(params, src)
		}
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "\tdi.RegisterCtor(%s, func(a []any) (any, error) {\n", fn.name)
	args := make([]string, len(params))
	for i, ty := range params {
		fmt.Fprintf(&b, "\t\tp%d, _ := a[%d].(%s)\n", i, i, ty)
		args[i] = "p" + strconv.Itoa(i)
	}
	call := fn.name + "(" + strings.Join(args, ", ") + ")"
	if nres == 2 {
		fmt.Fprintf(&b, "\t\treturn %s\n", call)
	} else {
		fmt.Fprintf(&b, "\t\treturn %s, nil\n", call)
	}
	b.WriteString("\t})\n")
	return b.String(), imports, ""
}

// nameable reports whether a parameter type can be written in the generated
// file, recording the imports it needs (alias -> import line).
func (p *genPkg) nameable(g *wireGraph, f *ast.File, e ast.Expr, imports map[string]string) bool {
	ok := true
	ast.Inspect(e, func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.SelectorExpr:
			id, isID := t.X.(*ast.Ident)
			if !isID {
				ok = false
				return false
			}
			found := false
			for _, imp := range f.Imports {
				ip, _ := strconv.Unquote(imp.Path.Value)
				if (imp.Name != nil && imp.Name.Name == id.Name) || (imp.Name == nil && p.pkgNameOf(g, ip) == id.Name) {
					imports[id.Name] = ip
					found = true
				}
			}
			if !found {
				ok = false
			}
			return false
		case *ast.FuncType, *ast.StructType, *ast.InterfaceType, *ast.ChanType:
			ok = false // keep adapters to plain, easily-nameable types
			return false
		}
		return true
	})
	return ok
}

func (p *genPkg) pkgNameOf(g *wireGraph, ip string) string {
	if dep := g.pkgs[ip]; dep != nil {
		return dep.name
	}
	return guessPkgName(ip)
}
