package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Generated JSON encoders for response types.
//
// The response types of a package are the results of its handler-shaped
// functions (func(ctx context.Context, in X) (Res, error)) and the second type
// argument of web.Endpoint[Req, Res] and web.Get/Post/...[Req, Res]. For each
// one that is (or contains) a struct declared in the package, graft generate
// writes an encoder that produces exactly the bytes encoding/json would (HTML
// escaping off). The generator reads source only, so it encodes what it can
// see: same-package structs and their fields of basic kinds, slices, string-keyed
// maps, pointers and time.Time. Anything else (another package's types,
// interfaces, a type with its own MarshalJSON or MarshalText) is handed to
// encoding/json from inside the generated code; a struct whose layout it cannot
// reproduce exactly (`,string`, `omitzero`, an embedded pointer, a type
// embedded twice, `omitempty` on a type it cannot see) stays reflective.

type jsonGen struct {
	p          *genPkg
	marshalers map[string]bool   // same-package types with MarshalJSON or MarshalText
	state      map[string]int    // struct name -> 0 unknown, 1 in progress, 2 encodable, 3 not
	why        map[string]string // struct name -> why it is not encodable
	fields     map[string][]*jsonField
	order      []string // encodable structs, in the order first decided
	roots      []ast.Expr
	vars       int
}

type jsonField struct {
	name   string // wire name
	path   string // Go selector from the struct value, e.g. "Base.ID"
	typ    ast.Expr
	omit   bool
	tagged bool
	index  []int
}

func newJSONGen(p *genPkg) *jsonGen {
	g := &jsonGen{p: p, marshalers: map[string]bool{}, state: map[string]int{}, why: map[string]string{}, fields: map[string][]*jsonField{}}
	for _, f := range p.files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
				continue
			}
			switch fd.Name.Name {
			case "MarshalJSON", "MarshalText":
				if n := recvName(fd.Recv.List[0].Type); n != "" {
					g.marshalers[n] = true
				}
			}
		}
	}
	return g
}

func recvName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return recvName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr:
		return recvName(t.X)
	case *ast.IndexListExpr:
		return recvName(t.X)
	}
	return ""
}

// findRoots collects the response types of the package's endpoints.
func (g *jsonGen) findRoots() {
	seen := map[string]bool{}
	add := func(e ast.Expr) {
		if star, ok := e.(*ast.StarExpr); ok {
			e = star.X // *T is registered with T
		}
		k := g.p.src(e)
		if !seen[k] && g.mentionsStruct(e, 0) {
			seen[k] = true
			g.roots = append(g.roots, e)
		}
	}
	endpointFuncs := map[string]bool{"Endpoint": true, "Get": true, "Post": true, "Put": true, "Patch": true, "Delete": true}
	for _, f := range g.p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IndexListExpr:
				if sel, ok := x.X.(*ast.SelectorExpr); ok && len(x.Indices) == 2 && endpointFuncs[sel.Sel.Name] {
					if id, ok := sel.X.(*ast.Ident); ok && g.p.webNames[id.Name] {
						add(x.Indices[1])
					}
				}
			case *ast.FuncDecl:
				if r := handlerResult(x.Type); r != nil {
					add(r)
				}
			case *ast.FuncLit:
				if r := handlerResult(x.Type); r != nil {
					add(r)
				}
			}
			return true
		})
	}
	sort.Slice(g.roots, func(i, j int) bool { return g.p.src(g.roots[i]) < g.p.src(g.roots[j]) })
}

// handlerResult returns Res for func(ctx context.Context, in X) (Res, error).
func handlerResult(ft *ast.FuncType) ast.Expr {
	if ft.Params == nil || ft.Results == nil || len(ft.Results.List) != 2 || len(ft.Results.List[0].Names) > 1 {
		return nil
	}
	var params []ast.Expr
	for _, f := range ft.Params.List {
		n := max(len(f.Names), 1)
		for range n {
			params = append(params, f.Type)
		}
	}
	if len(params) != 2 {
		return nil
	}
	if sel, ok := params[0].(*ast.SelectorExpr); !ok || sel.Sel.Name != "Context" {
		return nil
	} else if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "context" {
		return nil
	}
	if id, ok := ft.Results.List[1].Type.(*ast.Ident); !ok || id.Name != "error" {
		return nil
	}
	return ft.Results.List[0].Type
}

// mentionsStruct reports whether e is, or is built from, a struct of this package.
func (g *jsonGen) mentionsStruct(e ast.Expr, depth int) bool {
	if depth > 4 {
		return false
	}
	switch t := e.(type) {
	case *ast.Ident:
		gt := g.p.types[t.Name]
		return gt != nil && gt.st != nil && gt.spec.TypeParams == nil
	case *ast.StarExpr:
		return g.mentionsStruct(t.X, depth+1)
	case *ast.ArrayType:
		return t.Len == nil && g.mentionsStruct(t.Elt, depth+1)
	case *ast.MapType:
		return g.mentionsStruct(t.Value, depth+1)
	}
	return false
}

// encodable decides (once) whether struct name gets a generated encoder.
func (g *jsonGen) encodable(name string) bool {
	switch g.state[name] {
	case 1:
		return false // recursive: the inner reference is left to encoding/json
	case 2:
		return true
	case 3:
		return false
	}
	g.state[name] = 1
	reason := g.check(name)
	if reason != "" {
		g.state[name], g.why[name] = 3, reason
		return false
	}
	g.state[name] = 2
	g.order = append(g.order, name)
	return true
}

func (g *jsonGen) check(name string) string {
	t := g.p.types[name]
	switch {
	case t == nil || t.st == nil:
		return "not a struct"
	case t.spec.TypeParams != nil:
		return "generic"
	case g.marshalers[name]:
		return "has its own MarshalJSON or MarshalText"
	case g.reaches(name, t.spec.Type, map[string]bool{}, 0):
		return "recursive (a cyclic value must fail as encoding/json fails, not overflow the stack)"
	}
	fs, err := g.layout(t)
	if err != "" {
		return err
	}
	for _, f := range fs {
		if f.omit {
			if _, ok := g.emptyCheck("x", f.typ); !ok {
				return fmt.Sprintf("field %s: omitempty on a type the generator cannot see", f.path)
			}
		}
		g.touch(f.typ, 0) // decide nested structs first, so their encoders exist
	}
	g.fields[name] = fs
	return ""
}

// reaches reports whether type e refers (through fields, pointers, slices,
// maps and named types of this package) back to struct target.
func (g *jsonGen) reaches(target string, e ast.Expr, seen map[string]bool, depth int) bool {
	if depth > 32 {
		return true
	}
	switch t := e.(type) {
	case *ast.Ident:
		if seen[t.Name] {
			return false
		}
		gt := g.p.types[t.Name]
		if gt == nil {
			return false
		}
		if depth > 0 && t.Name == target {
			return true
		}
		seen[t.Name] = true
		return g.reaches(target, gt.spec.Type, seen, depth+1)
	case *ast.StructType:
		for _, f := range t.Fields.List {
			if g.reaches(target, f.Type, seen, depth+1) {
				return true
			}
		}
	case *ast.StarExpr:
		return g.reaches(target, t.X, seen, depth+1)
	case *ast.ArrayType:
		return g.reaches(target, t.Elt, seen, depth+1)
	case *ast.MapType:
		return g.reaches(target, t.Value, seen, depth+1)
	}
	return false
}

// touch decides the encodability of the structs a type refers to.
func (g *jsonGen) touch(e ast.Expr, depth int) {
	if depth > 8 {
		return
	}
	switch t := e.(type) {
	case *ast.Ident:
		if gt := g.p.types[t.Name]; gt != nil {
			if gt.st != nil {
				g.encodable(t.Name)
			} else if !g.marshalers[t.Name] {
				g.touch(gt.spec.Type, depth+1)
			}
		}
	case *ast.StarExpr:
		g.touch(t.X, depth+1)
	case *ast.ArrayType:
		g.touch(t.Elt, depth+1)
	case *ast.MapType:
		g.touch(t.Value, depth+1)
	}
}

// layout is encoding/json's field list for struct t: tags, embedded structs
// promoted, the shallowest name winning (a tagged one on a tie, otherwise
// neither), in declaration order.
func (g *jsonGen) layout(t *genType) ([]*jsonField, string) {
	var all []*jsonField
	embedded := map[string]bool{}
	var walk func(st *ast.StructType, prefix string, index []int) string
	walk = func(st *ast.StructType, prefix string, index []int) string {
		i := 0
		for _, f := range st.Fields.List {
			tag := ""
			if f.Tag != nil {
				if s, err := strconv.Unquote(f.Tag.Value); err == nil {
					tag = reflect.StructTag(s).Get("json")
				}
			}
			names := f.Names
			if len(names) == 0 {
				names = []*ast.Ident{{Name: embeddedName(f.Type)}}
			}
			for _, n := range names {
				idx := append(append([]int(nil), index...), i)
				i++
				if tag == "-" {
					continue
				}
				wire, opts, _ := strings.Cut(tag, ",")
				for _, o := range strings.Split(opts, ",") {
					if o == "string" || o == "omitzero" {
						return fmt.Sprintf("field %s uses `,%s`", prefix+n.Name, o)
					}
				}
				if wire != "" && !validJSONTag(wire) {
					// encoding/json's tag parsing of unusual names has varied
					// between versions: leave such a type to it.
					return fmt.Sprintf("field %s has an unusual json name %q", prefix+n.Name, wire)
				}
				omit := strings.Contains(","+opts+",", ",omitempty,")
				if len(f.Names) == 0 { // embedded
					switch et := f.Type.(type) {
					case *ast.StarExpr:
						return fmt.Sprintf("embedded pointer %s", prefix+n.Name)
					case *ast.Ident:
						gt := g.p.types[et.Name]
						if gt == nil {
							return fmt.Sprintf("embedded %s is not declared here", et.Name)
						}
						if gt.st != nil && wire == "" {
							if embedded[et.Name] || et.Name == t.name || gt.spec.TypeParams != nil || g.marshalers[et.Name] {
								return fmt.Sprintf("embedded %s cannot be promoted exactly", et.Name)
							}
							embedded[et.Name] = true
							if err := walk(gt.st, prefix+n.Name+".", idx); err != "" {
								return err
							}
							continue
						}
						if !ast.IsExported(n.Name) && gt.st == nil {
							continue
						}
					default:
						return fmt.Sprintf("embedded %s is not declared here", g.p.src(f.Type))
					}
				} else if !ast.IsExported(n.Name) {
					continue
				}
				name := wire
				if name == "" {
					name = n.Name
				}
				all = append(all, &jsonField{name: name, path: prefix + n.Name, typ: f.Type, omit: omit, tagged: wire != "", index: idx})
			}
		}
		return ""
	}
	if err := walk(t.st, "", nil); err != "" {
		return nil, err
	}
	// Dominance, as encoding/json: per name, fewest index steps, then tagged.
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.name != b.name {
			return a.name < b.name
		}
		if len(a.index) != len(b.index) {
			return len(a.index) < len(b.index)
		}
		return a.tagged && !b.tagged
	})
	var out []*jsonField
	for i := 0; i < len(all); {
		j := i + 1
		for j < len(all) && all[j].name == all[i].name {
			j++
		}
		if j-i == 1 || len(all[i].index) != len(all[i+1].index) || all[i].tagged != all[i+1].tagged {
			out = append(out, all[i])
		}
		i = j
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].index, out[j].index
		for k := 0; k < len(a) && k < len(b); k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return len(a) < len(b)
	})
	return out, ""
}

// validJSONTag is encoding/json's isValidTag.
func validJSONTag(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", c):
		case !unicode.IsLetter(c) && !unicode.IsDigit(c):
			return false
		}
	}
	return true
}

// underlying resolves a same-package named type to its definition, reporting
// whether any type on the way has its own marshaler.
func (g *jsonGen) underlying(e ast.Expr) (ast.Expr, bool) {
	custom := false
	for range 8 {
		id, ok := e.(*ast.Ident)
		if !ok {
			return e, custom
		}
		gt := g.p.types[id.Name]
		if gt == nil || gt.st != nil {
			return e, custom
		}
		if g.marshalers[id.Name] {
			custom = true
		}
		if gt.spec.Assign.IsValid() { // an alias keeps the target's methods
			e = gt.spec.Type
			continue
		}
		e = gt.spec.Type
	}
	return e, custom
}

// emptyCheck is the Go condition for "x is not empty" in omitempty's sense.
func (g *jsonGen) emptyCheck(x string, typ ast.Expr) (string, bool) {
	u, _ := g.underlying(typ)
	switch t := u.(type) {
	case *ast.Ident:
		if gt := g.p.types[t.Name]; gt != nil && gt.st != nil {
			return "", true // structs are never empty
		}
		switch t.Name {
		case "string":
			return "len(" + x + ") != 0", true
		case "bool":
			return "bool(" + x + ")", true
		case "any", "error":
			return x + " != nil", true
		}
		if _, ok := basics[t.Name]; ok {
			return x + " != 0", true
		}
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok && id.Name == "time" {
			switch t.Sel.Name {
			case "Time":
				return "", true
			case "Duration":
				return x + " != 0", true
			}
		}
	case *ast.StarExpr, *ast.InterfaceType, *ast.FuncType, *ast.ChanType:
		return x + " != nil", true
	case *ast.ArrayType:
		if t.Len == nil {
			return "len(" + x + ") != 0", true
		}
	case *ast.MapType:
		return "len(" + x + ") != 0", true
	}
	return "", false
}

func (g *jsonGen) v() string { g.vars++; return "x" + strconv.Itoa(g.vars) }

// value writes code that encodes the Go expression x of type typ. addr is the
// Go expression telling whether encoding/json would see x as addressable.
func (g *jsonGen) value(w *bytes.Buffer, x string, typ ast.Expr, addr string, depth int) {
	fallback := func() {
		switch addr {
		case "false":
			fmt.Fprintf(w, "if err := web.JSONValue(buf, %s); err != nil {\nreturn err\n}\n", x)
		case "true":
			fmt.Fprintf(w, "if err := web.JSONValue(buf, &%s); err != nil {\nreturn err\n}\n", x)
		default:
			fmt.Fprintf(w, "if %s {\nif err := web.JSONValue(buf, &%s); err != nil {\nreturn err\n}\n} else if err := web.JSONValue(buf, %s); err != nil {\nreturn err\n}\n", addr, x, x)
		}
	}
	if depth > 6 {
		fallback()
		return
	}
	// A struct of this package with an encoder of its own.
	if id, ok := typ.(*ast.Ident); ok {
		if gt := g.p.types[id.Name]; gt != nil && gt.st != nil {
			if g.encodable(id.Name) {
				fmt.Fprintf(w, "if err := graftJSON_%s(buf, &%s, %s); err != nil {\nreturn err\n}\n", id.Name, x, addr)
			} else {
				fallback()
			}
			return
		}
	}
	u, custom := g.underlying(typ)
	if custom {
		fallback()
		return
	}
	named := u != typ
	conv := func(to string) string {
		if named {
			return to + "(" + x + ")"
		}
		return x
	}
	switch t := u.(type) {
	case *ast.Ident:
		switch b, ok := basics[t.Name]; {
		case t.Name == "string":
			fmt.Fprintf(w, "web.JSONString(buf, %s)\n", conv("string"))
		case t.Name == "bool":
			fmt.Fprintf(w, "web.JSONBool(buf, %s)\n", conv("bool"))
		case ok && b.k == "int":
			fmt.Fprintf(w, "web.JSONInt(buf, int64(%s))\n", x)
		case ok && b.k == "uint":
			fmt.Fprintf(w, "web.JSONUint(buf, uint64(%s))\n", x)
		case ok && b.k == "float":
			fmt.Fprintf(w, "if err := web.JSONFloat(buf, float64(%s), %s); err != nil {\nreturn err\n}\n", x, b.bits)
		case t.Name == "any":
			fmt.Fprintf(w, "if err := web.JSONValue(buf, %s); err != nil {\nreturn err\n}\n", x)
		default:
			fallback()
		}
	case *ast.SelectorExpr:
		id, _ := t.X.(*ast.Ident)
		switch {
		case id != nil && id.Name == "time" && t.Sel.Name == "Time" && !named:
			fmt.Fprintf(w, "if err := web.JSONTime(buf, %s); err != nil {\nreturn err\n}\n", x)
		case id != nil && id.Name == "time" && t.Sel.Name == "Duration":
			fmt.Fprintf(w, "web.JSONInt(buf, int64(%s))\n", x)
		default:
			fallback()
		}
	case *ast.StarExpr:
		if g.needsFallback(t.X, depth+1) {
			fallback()
			return
		}
		fmt.Fprintf(w, "if %s == nil {\nbuf.WriteString(\"null\")\n} else {\n", x)
		if id, ok := t.X.(*ast.Ident); ok && g.isStruct(id.Name) {
			fmt.Fprintf(w, "if err := graftJSON_%s(buf, %s, true); err != nil {\nreturn err\n}\n", id.Name, x)
		} else {
			g.value(w, "(*"+x+")", t.X, "true", depth+1)
		}
		w.WriteString("}\n")
	case *ast.ArrayType:
		if t.Len != nil {
			fallback()
			return
		}
		if eu, ecustom := g.underlying(t.Elt); !ecustom {
			if id, ok := eu.(*ast.Ident); ok && (id.Name == "byte" || id.Name == "uint8") {
				// encoding/json writes a byte slice as base64, also of a named byte
				// type; Go converts only the plain ones to []byte.
				if lit, ok := t.Elt.(*ast.Ident); ok && (lit.Name == "byte" || lit.Name == "uint8") {
					fmt.Fprintf(w, "web.JSONBytes(buf, %s)\n", conv("[]byte"))
				} else {
					fallback()
				}
				return
			}
		}
		i := g.v()
		fmt.Fprintf(w, "if %s == nil {\nbuf.WriteString(\"null\")\n} else {\nbuf.WriteByte('[')\nfor %s := range %s {\nif %s > 0 {\nbuf.WriteByte(',')\n}\n", x, i, x, i)
		g.value(w, x+"["+i+"]", t.Elt, "true", depth+1)
		w.WriteString("}\nbuf.WriteByte(']')\n}\n")
	case *ast.MapType:
		ku, kcustom := g.underlying(t.Key)
		if kid, ok := ku.(*ast.Ident); kcustom || !ok || kid.Name != "string" {
			fallback()
			return
		}
		j, k, mv := g.v(), g.v(), g.v()
		fmt.Fprintf(w, "if %s == nil {\nbuf.WriteString(\"null\")\n} else {\nbuf.WriteByte('{')\nfor %s, %s := range web.JSONKeys(%s) {\nif %s > 0 {\nbuf.WriteByte(',')\n}\nweb.JSONString(buf, string(%s))\nbuf.WriteByte(':')\n%s := %s[%s]\n", x, j, k, x, j, k, mv, x, k)
		g.value(w, mv, t.Value, "false", depth+1)
		fmt.Fprintf(w, "_ = %s\n}\nbuf.WriteByte('}')\n}\n", mv)
	case *ast.InterfaceType:
		fmt.Fprintf(w, "if err := web.JSONValue(buf, %s); err != nil {\nreturn err\n}\n", x)
	default:
		fallback()
	}
}

func (g *jsonGen) isStruct(name string) bool {
	gt := g.p.types[name]
	return gt != nil && gt.st != nil && g.encodable(name)
}

// needsFallback reports whether a pointer's target is better left to
// encoding/json as a whole (it then also handles nil and pointer marshalers).
func (g *jsonGen) needsFallback(e ast.Expr, depth int) bool {
	if id, ok := e.(*ast.Ident); ok {
		if gt := g.p.types[id.Name]; gt != nil && gt.st != nil {
			return !g.encodable(id.Name)
		}
	}
	u, custom := g.underlying(e)
	if custom {
		return true
	}
	switch t := u.(type) {
	case *ast.Ident:
		_, ok := basics[t.Name]
		return !ok && t.Name != "string" && t.Name != "bool"
	case *ast.SelectorExpr:
		id, _ := t.X.(*ast.Ident)
		return !(id != nil && id.Name == "time" && (t.Sel.Name == "Time" && u == e || t.Sel.Name == "Duration"))
	case *ast.StarExpr:
		return g.needsFallback(t.X, depth+1)
	case *ast.ArrayType:
		return t.Len != nil
	case *ast.MapType:
		return false
	}
	return true
}

// structEncoder writes graftJSON_<name>. Until a field is certainly written,
// whether the next needs a comma is known only at run time (omitempty).
func (g *jsonGen) structEncoder(w *bytes.Buffer, name string) {
	fmt.Fprintf(w, "\nfunc graftJSON_%s(buf *bytes.Buffer, v *%s, addr bool) error {\n_ = addr\n", name, name)
	fs := g.fields[name]
	var body bytes.Buffer
	surely, maybe, usesWrote := false, false, false
	for _, f := range fs {
		x := "v." + f.path
		cond := ""
		if f.omit {
			cond, _ = g.emptyCheck(x, f.typ)
		}
		if cond != "" {
			fmt.Fprintf(&body, "if %s {\n", cond)
		}
		switch {
		case surely:
			fmt.Fprintf(&body, "buf.WriteString(%q)\n", ","+jsonKey(f.name))
		case !maybe:
			fmt.Fprintf(&body, "buf.WriteString(%q)\n", jsonKey(f.name))
		default:
			usesWrote = true
			fmt.Fprintf(&body, "if wrote {\nbuf.WriteByte(',')\n}\nbuf.WriteString(%q)\n", jsonKey(f.name))
		}
		g.value(&body, x, f.typ, "addr", 0)
		if cond != "" {
			if !surely {
				body.WriteString("wrote = true\n")
				maybe = true
			}
			body.WriteString("}\n")
		} else {
			surely = true
		}
	}
	if usesWrote || maybe {
		w.WriteString("wrote := false\n_ = wrote\n")
	}
	w.WriteString("buf.WriteByte('{')\n")
	w.Write(body.Bytes())
	w.WriteString("buf.WriteByte('}')\nreturn nil\n}\n")
}

// jsonKey is the "name": text encoding/json writes for a field.
func jsonKey(name string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range name {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteString(`":`)
	return b.String()
}

// generateJSON returns the encoders and the init statements that register them.
func generateJSON(p *genPkg) (code string, inits []string, n int) {
	g := newJSONGen(p)
	g.findRoots()
	type root struct {
		expr ast.Expr
		fn   string
	}
	var roots []root
	for _, r := range g.roots {
		if id, ok := r.(*ast.Ident); ok {
			if g.encodable(id.Name) {
				roots = append(roots, root{r, "graftJSON_" + id.Name})
			} else {
				p.warnings = append(p.warnings, fmt.Sprintf("response %s is encoded by encoding/json: %s", id.Name, g.why[id.Name]))
			}
			continue
		}
		if g.needsFallback(r, 0) {
			continue
		}
		g.touch(r, 0)
		roots = append(roots, root{r, ""})
	}
	if len(roots) == 0 {
		return "", nil, 0
	}
	var w bytes.Buffer
	// Composite roots ([]T, map[string]T, ...) get a function of their own.
	var rootFns bytes.Buffer
	for i, r := range roots {
		if r.fn != "" {
			continue
		}
		roots[i].fn = fmt.Sprintf("graftJSONRoot%d", i)
		fmt.Fprintf(&rootFns, "\n// graftJSONRoot%d encodes %s.\nfunc graftJSONRoot%d(buf *bytes.Buffer, v *%s, addr bool) error {\n", i, p.src(r.expr), i, p.src(r.expr))
		g.value(&rootFns, "(*v)", r.expr, "addr", 0)
		rootFns.WriteString("return nil\n}\n")
	}
	sort.Strings(g.order)
	for _, name := range g.order {
		g.structEncoder(&w, name)
	}
	w.Write(rootFns.Bytes())
	for _, r := range roots {
		inits = append(inits, fmt.Sprintf("\tweb.RegisterEncoder(%s)\n", r.fn))
	}
	return w.String(), inits, len(roots)
}
