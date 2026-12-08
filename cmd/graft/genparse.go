package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

const webImportPath = "github.com/Octophyn/graft/web"

// genPkg is one analysed package.
type genPkg struct {
	dir, importPath, name string
	fset                  *token.FileSet
	types                 map[string]*genType
	warnings              []string

	usesWeb    bool
	webNames   map[string]bool // local names of the web package, across files
	files      []*ast.File     // sorted by file name
	graftName  []string        // per file: local name of the core graft package, "" if not imported
	dbName     []string        // per file: local name of the db package, "" if not imported
	queryTypes []string        // struct types used by named queries (db.One, db.Many, db.Exec, db.CopyFrom)
	funcs      map[string]*wireFn
	sites      []*site
}

type genType struct {
	name   string
	spec   *ast.TypeSpec
	st     *ast.StructType // nil when the type is not a struct
	doc    string
	fields []*genField
	decls  map[string]*genDecl // from Fields(), by Go field name
	// declErr is set when Fields() exists but cannot be translated: the type
	// (and anything that depends on it) stays on the reflective path.
	declErr string
	webName string // local name of the web package in this type's file
}

type genField struct {
	name string // Go field name (the type name for an embedded field)
	typ  ast.Expr
	json string // wire name in bodies: tag name, else the Go name
	tag  string // the json tag's name exactly ("" when untagged, "-" when skipped)
	doc  string
}

// genDecl is one entry of a Fields() method.
type genDecl struct {
	ctor     string // PathParam QueryParam HeaderParam CookieParam Field
	wire     string // .Name override
	required bool
	rules    []genRule
	enum     []ast.Expr
	def      ast.Expr
}

type genRule struct {
	name string // min max minlen maxlen len email url uuid
	arg  ast.Expr
}

// parsePackage analyses the non-test, non-generated files of one directory.
// It returns nil if the directory has no Go files.
func parsePackage(dir, importPath string) (*genPkg, error) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool {
		n := fi.Name()
		return strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") && n != genFileName
	}, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	if len(pkgs) > 1 {
		return nil, fmt.Errorf("%s: more than one package in a directory", dir)
	}
	var pkg *ast.Package
	for _, p := range pkgs {
		pkg = p
	}
	gp := &genPkg{dir: dir, importPath: importPath, name: pkg.Name, fset: fset, types: map[string]*genType{}}
	usesWeb := false
	usesGraft := false
	names := make([]string, 0, len(pkg.Files))
	for n := range pkg.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, fn := range names {
		f := pkg.Files[fn]
		webName, graftName, dbName := "", "", ""
		for _, imp := range f.Imports {
			switch p, _ := strconv.Unquote(imp.Path.Value); p {
			case webImportPath:
				usesWeb = true
				webName = "web"
				if imp.Name != nil {
					webName = imp.Name.Name
				}
				if gp.webNames == nil {
					gp.webNames = map[string]bool{}
				}
				gp.webNames[webName] = true
			case graftImportPath:
				usesGraft = true
				graftName = "graft"
				if imp.Name != nil {
					graftName = imp.Name.Name
				}
			case dbImportPath:
				dbName = "db"
				if imp.Name != nil {
					dbName = imp.Name.Name
				}
			}
		}
		gp.files = append(gp.files, f)
		gp.graftName = append(gp.graftName, graftName)
		gp.dbName = append(gp.dbName, dbName)
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, s := range gd.Specs {
				ts := s.(*ast.TypeSpec)
				t := &genType{name: ts.Name.Name, spec: ts, decls: map[string]*genDecl{}, webName: webName}
				doc := ts.Doc
				if doc == nil && len(gd.Specs) == 1 {
					doc = gd.Doc
				}
				t.doc = docText(doc)
				if st, ok := ts.Type.(*ast.StructType); ok {
					t.st = st
					t.fields = structFields(st)
				}
				gp.types[t.name] = t
			}
		}
	}
	// Packages that use neither module still take part in the wiring check: they
	// declare the types and constructors other packages register.
	_ = usesGraft
	gp.usesWeb = usesWeb
	gp.scanWiring()
	gp.scanQueryTypes()
	// Second pass: Fields() methods.
	for _, fn := range names {
		f := pkg.Files[fn]
		webName := ""
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == webImportPath {
				webName = "web"
				if imp.Name != nil {
					webName = imp.Name.Name
				}
			}
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Name.Name != "Fields" || len(fd.Recv.List) != 1 {
				continue
			}
			star, ok := fd.Recv.List[0].Type.(*ast.StarExpr)
			if !ok {
				continue
			}
			id, ok := star.X.(*ast.Ident)
			if !ok {
				continue
			}
			t := gp.types[id.Name]
			if t == nil {
				continue
			}
			recv := ""
			if len(fd.Recv.List[0].Names) > 0 {
				recv = fd.Recv.List[0].Names[0].Name
			}
			t.decls, t.declErr = analyseFields(fd, recv, webName)
		}
	}
	return gp, nil
}

func docText(g *ast.CommentGroup) string {
	if g == nil {
		return ""
	}
	return strings.TrimSpace(g.Text())
}

func structFields(st *ast.StructType) []*genField {
	var out []*genField
	for _, f := range st.Fields.List {
		doc := docText(f.Doc)
		if doc == "" {
			doc = docText(f.Comment)
		}
		var tag reflect.StructTag
		if f.Tag != nil {
			if s, err := strconv.Unquote(f.Tag.Value); err == nil {
				tag = reflect.StructTag(s)
			}
		}
		add := func(name string) {
			if !ast.IsExported(name) {
				return
			}
			raw := strings.Split(tag.Get("json"), ",")[0]
			j := raw
			if j == "" || j == "-" {
				j = name
			}
			out = append(out, &genField{name: name, typ: f.Type, json: j, tag: raw, doc: doc})
		}
		if len(f.Names) == 0 { // embedded: named after its type
			add(embeddedName(f.Type))
			continue
		}
		for _, n := range f.Names {
			add(n.Name)
		}
	}
	return out
}

func embeddedName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return embeddedName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.IndexExpr:
		return embeddedName(t.X)
	}
	return "?"
}

var ctors = map[string]bool{"PathParam": true, "QueryParam": true, "HeaderParam": true, "CookieParam": true, "Field": true}

// analyseFields reads a Fields() method of the strict shape
//
//	func (r *T) Fields() []web.Decl { return []web.Decl{ web.X(&r.F).Rule(...)..., } }
//
// Anything else (helper variables, loops, calls the generator does not know)
// is reported, and the type stays on the reflective path.
func analyseFields(fd *ast.FuncDecl, recv, webName string) (map[string]*genDecl, string) {
	out := map[string]*genDecl{}
	if recv == "" || recv == "_" {
		return out, "Fields() needs a named receiver"
	}
	if fd.Body == nil || len(fd.Body.List) != 1 {
		return nil, "Fields() must be a single return statement"
	}
	ret, ok := fd.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return nil, "Fields() must be a single return statement"
	}
	lit, ok := ret.Results[0].(*ast.CompositeLit)
	if !ok {
		return nil, "Fields() must return a []web.Decl literal"
	}
	for _, elt := range lit.Elts {
		field, d, err := analyseDecl(elt, recv, webName)
		if err != "" {
			return nil, err
		}
		if _, dup := out[field]; dup {
			return nil, "field " + field + " is declared twice"
		}
		out[field] = d
	}
	return out, ""
}

func analyseDecl(e ast.Expr, recv, webName string) (string, *genDecl, string) {
	type call struct {
		method string
		args   []ast.Expr
	}
	var chain []call
	d := &genDecl{}
	for {
		ce, ok := e.(*ast.CallExpr)
		if !ok {
			return "", nil, "a declaration must be a chain of calls starting at web.PathParam/QueryParam/HeaderParam/CookieParam/Field"
		}
		sel, ok := ce.Fun.(*ast.SelectorExpr)
		if !ok {
			return "", nil, "unsupported call in a declaration"
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == webName {
			if !ctors[sel.Sel.Name] || len(ce.Args) != 1 {
				return "", nil, "unsupported constructor web." + sel.Sel.Name
			}
			d.ctor = sel.Sel.Name
			u, ok := ce.Args[0].(*ast.UnaryExpr)
			if !ok || u.Op != token.AND {
				return "", nil, "a declaration must reference a field as &" + recv + ".Field"
			}
			fs, ok := u.X.(*ast.SelectorExpr)
			if !ok {
				return "", nil, "a declaration must reference a field as &" + recv + ".Field"
			}
			if rid, ok := fs.X.(*ast.Ident); !ok || rid.Name != recv {
				return "", nil, "a declaration must reference a direct field of the receiver"
			}
			// Apply the collected methods innermost-first.
			for i := len(chain) - 1; i >= 0; i-- {
				if msg := d.apply(chain[i].method, chain[i].args); msg != "" {
					return "", nil, msg
				}
			}
			return fs.Sel.Name, d, ""
		}
		chain = append(chain, call{sel.Sel.Name, ce.Args})
		e = sel.X
	}
}

func (d *genDecl) apply(method string, args []ast.Expr) string {
	need := func(n int) string {
		if len(args) != n {
			return method + " takes " + strconv.Itoa(n) + " argument(s)"
		}
		return ""
	}
	switch method {
	case "Doc", "Example": // documentation only: handled by the descriptor at runtime
	case "Required":
		d.required = true
	case "Name":
		if msg := need(1); msg != "" {
			return msg
		}
		lit, ok := args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return "Name needs a string literal"
		}
		d.wire, _ = strconv.Unquote(lit.Value)
	case "Default":
		if msg := need(1); msg != "" {
			return msg
		}
		d.def = args[0]
	case "Min", "Max", "MinLen", "MaxLen", "Len":
		if msg := need(1); msg != "" {
			return msg
		}
		d.rules = append(d.rules, genRule{strings.ToLower(method), args[0]})
	case "Range":
		if msg := need(2); msg != "" {
			return msg
		}
		d.rules = append(d.rules, genRule{"min", args[0]}, genRule{"max", args[1]})
	case "OneOf":
		d.enum = append(d.enum, args...)
	case "Email", "URL", "UUID":
		d.rules = append(d.rules, genRule{name: strings.ToLower(method)})
	default:
		return "unsupported declaration method ." + method + "()"
	}
	return ""
}

// ---- type resolution

// kind describes a Go type as far as the generator needs.
type kind struct {
	k          string // string bool int uint float duration time upload slice map ptr struct other foreign
	bits       string // size expression for int/uint/float helpers
	base       string // underlying basic type name for helper type arguments
	expr       string // source text of the declared type (for conversions)
	named      bool   // a defined type: values need a conversion from the basic type
	elem       *kind
	structName string
}

var basics = map[string]struct{ k, bits string }{
	"string": {"string", ""}, "bool": {"bool", ""},
	"int": {"int", "strconv.IntSize"}, "int8": {"int", "8"}, "int16": {"int", "16"}, "int32": {"int", "32"}, "int64": {"int", "64"}, "rune": {"int", "32"},
	"uint": {"uint", "strconv.IntSize"}, "uint8": {"uint", "8"}, "uint16": {"uint", "16"}, "uint32": {"uint", "32"}, "uint64": {"uint", "64"}, "byte": {"uint", "8"}, "uintptr": {"uint", "64"},
	"float32": {"float", "32"}, "float64": {"float", "64"},
}

func (p *genPkg) resolve(e ast.Expr, depth int) *kind {
	if depth > 8 {
		return &kind{k: "other"}
	}
	switch t := e.(type) {
	case *ast.Ident:
		if b, ok := basics[t.Name]; ok {
			return &kind{k: b.k, bits: b.bits, base: t.Name, expr: t.Name}
		}
		if t.Name == "any" || t.Name == "error" {
			return &kind{k: "other", expr: t.Name}
		}
		gt := p.types[t.Name]
		if gt == nil {
			return &kind{k: "foreign", expr: t.Name} // a type we cannot see (dot import, generics...)
		}
		if gt.st != nil {
			return &kind{k: "struct", structName: t.Name, expr: t.Name, named: true}
		}
		u := p.resolve(gt.spec.Type, depth+1)
		c := *u
		c.expr, c.named = t.Name, true
		return &c
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok && p.webNames[id.Name] && t.Sel.Name == "Upload" {
			return &kind{k: "upload", expr: id.Name + ".Upload"}
		}
		if id, ok := t.X.(*ast.Ident); ok && id.Name == "time" {
			switch t.Sel.Name {
			case "Time":
				return &kind{k: "time", expr: "time.Time"}
			case "Duration":
				return &kind{k: "duration", expr: "time.Duration", base: "int64", bits: "64"}
			}
		}
		return &kind{k: "foreign", expr: p.src(e)}
	case *ast.StarExpr:
		el := p.resolve(t.X, depth+1)
		return &kind{k: "ptr", elem: el, expr: "*" + el.expr}
	case *ast.ArrayType:
		if t.Len != nil {
			return &kind{k: "other", expr: p.src(e)}
		}
		el := p.resolve(t.Elt, depth+1)
		return &kind{k: "slice", elem: el, expr: "[]" + el.expr}
	case *ast.MapType:
		return &kind{k: "map", expr: p.src(e)}
	case *ast.InterfaceType:
		return &kind{k: "other", expr: "any"}
	}
	return &kind{k: "other", expr: p.src(e)}
}

// src prints an expression as Go source.
func (p *genPkg) src(e ast.Expr) string {
	var sb strings.Builder
	_ = printer.Fprint(&sb, p.fset, e)
	return sb.String()
}
