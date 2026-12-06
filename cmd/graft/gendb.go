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

const dbImportPath = "github.com/Octophyn/graft/db"

// scanQueryTypes records the struct types this package uses as the
// parameters or rows of named queries (db.One[P, R], db.Many[P, R],
// db.Exec[P], db.CopyFrom[R]).
func (p *genPkg) scanQueryTypes() {
	seen := map[string]bool{}
	for i, f := range p.files {
		dbName := p.dbName[i]
		if dbName == "" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var x ast.Expr
			var args []ast.Expr
			switch fun := call.Fun.(type) {
			case *ast.IndexExpr:
				x, args = fun.X, []ast.Expr{fun.Index}
			case *ast.IndexListExpr:
				x, args = fun.X, fun.Indices
			default:
				return true
			}
			sel, ok := x.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); !ok || id.Name != dbName {
				return true
			}
			switch sel.Sel.Name {
			case "One", "Many", "Exec", "CopyFrom":
			default:
				return true
			}
			for _, a := range args {
				if id, ok := a.(*ast.Ident); ok {
					if t, ok := p.types[id.Name]; ok && t.st != nil && !seen[id.Name] {
						seen[id.Name] = true
						p.queryTypes = append(p.queryTypes, id.Name)
					}
				}
			}
			return true
		})
	}
	sort.Strings(p.queryTypes)
}

// dbSnake is the db package's column name for a Go field name; it must stay
// identical to db.snake (a generated codec that disagrees is not used).
func dbSnake(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if unicode.IsUpper(c) {
			if i > 0 && (unicode.IsLower(r[i-1]) || unicode.IsDigit(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
				b.WriteByte('_')
			}
			c = unicode.ToLower(c)
		}
		b.WriteRune(c)
	}
	return b.String()
}

type rowField struct {
	goName string
	column string
	list   bool
}

// rowFields maps a struct onto columns the way db's planFor does.
func (p *genPkg) rowFields(t *genType) ([]rowField, string) {
	var out []rowField
	seen := map[string]string{}
	for _, f := range t.st.Fields.List {
		var names []string
		if len(f.Names) == 0 {
			base := f.Type
			if s, ok := base.(*ast.StarExpr); ok {
				base = s.X
			}
			switch b := base.(type) {
			case *ast.Ident:
				names = []string{b.Name}
			case *ast.SelectorExpr:
				names = []string{b.Sel.Name}
			default:
				return nil, "an embedded field of an unusual type"
			}
		} else {
			for _, n := range f.Names {
				names = append(names, n.Name)
			}
		}
		tag := ""
		if f.Tag != nil {
			if s, err := strconv.Unquote(f.Tag.Value); err == nil {
				tag, _, _ = strings.Cut(reflect.StructTag(s).Get("db"), ",")
			}
		}
		for _, n := range names {
			if !ast.IsExported(n) || tag == "-" {
				continue
			}
			col := dbSnake(n)
			if tag != "" {
				col = strings.ToLower(tag)
			}
			if prev, dup := seen[col]; dup {
				return nil, fmt.Sprintf("fields %s and %s both map to column %q", prev, n, col)
			}
			seen[col] = n
			out = append(out, rowField{goName: n, column: col, list: p.isListExpr(f.Type)})
		}
	}
	if len(out) == 0 {
		return nil, "no exported fields"
	}
	return out, ""
}

// isListExpr reports a slice type that is a list of values ([]T, not []byte),
// written as such or as a local named slice type. Imported named types are
// not lists to the generator; the runtime compares with reflection and does
// not use a codec that disagrees.
func (p *genPkg) isListExpr(e ast.Expr) bool {
	switch t := e.(type) {
	case *ast.ArrayType:
		if t.Len != nil {
			return false
		}
		if id, ok := t.Elt.(*ast.Ident); ok && (id.Name == "byte" || id.Name == "uint8") {
			return false
		}
		return true
	case *ast.Ident:
		if lt, ok := p.types[t.Name]; ok && lt.spec != nil {
			return p.isListExpr(lt.spec.Type)
		}
	}
	return false
}

// rowCodecs emits a RowCodec for each named-query type, and its registration.
func (p *genPkg) rowCodecs() (string, []string) {
	var code bytes.Buffer
	var inits []string
	for _, name := range p.queryTypes {
		t := p.types[name]
		fields, why := p.rowFields(t)
		if why != "" {
			p.warnings = append(p.warnings, fmt.Sprintf("%s stays on the reflective path for named queries: %s", name, why))
			continue
		}
		fmt.Fprintf(&code, "\nfunc graftRowField%s(v *%s, name string) any {\n\tswitch name {\n", name, name)
		for _, f := range fields {
			fmt.Fprintf(&code, "\tcase %q:\n\t\treturn &v.%s\n", f.column, f.goName)
		}
		code.WriteString("\t}\n\treturn nil\n}\n")
		fmt.Fprintf(&code, "\nfunc graftRowValue%s(v *%s, name string) (any, bool) {\n\tswitch name {\n", name, name)
		for _, f := range fields {
			fmt.Fprintf(&code, "\tcase %q:\n\t\treturn v.%s, true\n", f.column, f.goName)
		}
		code.WriteString("\t}\n\treturn nil, false\n}\n")
		fmt.Fprintf(&code, "\nfunc graftRowList%s(v *%s, name string) ([]any, bool) {\n", name, name)
		lists := 0
		for _, f := range fields {
			if !f.list {
				continue
			}
			if lists == 0 {
				code.WriteString("\tswitch name {\n")
			}
			lists++
			fmt.Fprintf(&code, "\tcase %q:\n\t\tout := make([]any, len(v.%s))\n\t\tfor i, x := range v.%s {\n\t\t\tout[i] = x\n\t\t}\n\t\treturn out, true\n", f.column, f.goName, f.goName)
		}
		if lists > 0 {
			code.WriteString("\t}\n")
		} else {
			code.WriteString("\t_, _ = v, name\n")
		}
		code.WriteString("\treturn nil, false\n}\n")
		inits = append(inits, fmt.Sprintf("\tdb.RegisterRowCodec(db.RowCodec[%s]{Field: graftRowField%s, Value: graftRowValue%s, List: graftRowList%s})\n", name, name, name, name))
	}
	return code.String(), inits
}
