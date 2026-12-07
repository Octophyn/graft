package db

import (
	"bytes"
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// The "db gen" tool command (graft db gen): Go types and declarations for the
// named queries, from the database itself, so the SQL is the only thing
// written by hand.
//
//	graft db gen --out internal/store/queries_gen.go [--package store] [--check]
//
// Result columns are described by running each read inside LIMIT 0 in a
// rolled-back, read-only transaction, then traced to their table column
// (type, NOT NULL) in the catalog; the side of an outer join is nullable.
// Parameter types come from Postgres itself (PREPARE), and elsewhere from
// what they are compared with, inserted into or assigned to. Annotations
// settle what cannot be inferred: notnull(...), nullable(...), types(...).

// catColumn is a column of the schema.
type catColumn struct {
	table, name, dbType string
	notNull             bool
}

type catalog struct {
	byTable map[string]map[string]catColumn // table -> column -> column
}

// readCatalog lists the columns of the current schema.
func (d *DB) readCatalog(ctx context.Context) (*catalog, error) {
	c := &catalog{byTable: map[string]map[string]catColumn{}}
	add := func(cc catColumn) {
		cc.table, cc.name = strings.ToLower(cc.table), strings.ToLower(cc.name)
		if c.byTable[cc.table] == nil {
			c.byTable[cc.table] = map[string]catColumn{}
		}
		c.byTable[cc.table][cc.name] = cc
	}
	var q string
	switch d.dialect.Name() {
	case "postgres":
		q = `SELECT table_name, column_name, CASE WHEN data_type = 'ARRAY' THEN udt_name ELSE data_type END, is_nullable = 'NO'
			FROM information_schema.columns WHERE table_schema = current_schema()`
	case "mysql":
		q = `SELECT table_name, column_name, column_type, is_nullable = 'NO'
			FROM information_schema.columns WHERE table_schema = DATABASE()`
	case "sqlite":
		q = `SELECT m.name, p.name, p.type, p."notnull" OR (p.pk > 0 AND upper(p.type) = 'INTEGER')
			FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type IN ('table', 'view')`
	default:
		return nil, fmt.Errorf("db gen does not know the %s dialect", d.dialect.Name())
	}
	rows, err := d.pool.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cc catColumn
		if err := rows.Scan(&cc.table, &cc.name, &cc.dbType, &cc.notNull); err != nil {
			return nil, err
		}
		add(cc)
	}
	return c, rows.Err()
}

// goTypeOf maps a database column type to a Go type ("" when unknown).
func goTypeOf(dialect, dbType string) string {
	t := strings.ToLower(strings.TrimSpace(dbType))
	if dialect == "postgres" && strings.HasPrefix(t, "_") { // an array: _int8, _text
		if el := goTypeOf(dialect, t[1:]); el != "" {
			return "[]" + el
		}
		return ""
	}
	base := t
	if i := strings.IndexAny(base, "( "); i >= 0 && !strings.HasPrefix(base, "double") && !strings.HasPrefix(base, "character") &&
		!strings.HasPrefix(base, "timestamp") && !strings.HasPrefix(base, "time ") {
		base = base[:i]
	}
	switch {
	case t == "tinyint(1)" || base == "boolean" || base == "bool":
		return "bool"
	case base == "smallint" || base == "int2" || base == "smallserial":
		return "int16"
	case base == "integer" && dialect == "sqlite", base == "bigint", base == "int8", base == "bigserial", base == "serial8":
		return "int64"
	case base == "integer", base == "int", base == "int4", base == "serial", base == "mediumint":
		return "int32"
	case base == "tinyint":
		return "int8"
	case dialect == "sqlite" && strings.Contains(t, "int"):
		return "int64"
	case base == "real" && dialect != "sqlite", base == "float4", base == "float" && dialect == "mysql":
		return "float32"
	case base == "real", strings.HasPrefix(t, "double"), base == "float8", base == "float":
		return "float64"
	case base == "numeric", base == "decimal", base == "money":
		return "string" // exact: no float rounding
	case strings.HasPrefix(t, "character"), base == "text", base == "varchar", base == "char", base == "uuid", base == "citext",
		base == "enum", base == "set", base == "tinytext", base == "mediumtext", base == "longtext", base == "name", base == "clob",
		base == "inet", base == "cidr", strings.Contains(t, "char"), strings.Contains(t, "clob"):
		return "string"
	case base == "bytea", base == "blob", base == "binary", base == "varbinary", base == "tinyblob", base == "mediumblob", base == "longblob":
		return "[]byte"
	case base == "json", base == "jsonb":
		return "json.RawMessage"
	case strings.HasPrefix(t, "timestamp"), base == "datetime", base == "date", base == "timestamptz":
		return "time.Time"
	case strings.HasPrefix(t, "time"):
		return "string" // a time of day
	}
	return ""
}

// goTypeOfScan maps a driver's scan type to a Go type (nullable when it is
// a sql.Null* type or a pointer).
func goTypeOfScan(t reflect.Type) (string, bool) {
	if t == nil {
		return "", false
	}
	switch t {
	case reflect.TypeFor[stdsql.NullString]():
		return "string", true
	case reflect.TypeFor[stdsql.NullInt64]():
		return "int64", true
	case reflect.TypeFor[stdsql.NullInt32]():
		return "int32", true
	case reflect.TypeFor[stdsql.NullInt16]():
		return "int16", true
	case reflect.TypeFor[stdsql.NullFloat64]():
		return "float64", true
	case reflect.TypeFor[stdsql.NullBool]():
		return "bool", true
	case reflect.TypeFor[stdsql.NullTime]():
		return "time.Time", true
	case reflect.TypeFor[time.Time]():
		return "time.Time", false
	}
	nullable := false
	if t.Kind() == reflect.Pointer {
		t, nullable = t.Elem(), true
	}
	switch t.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64, reflect.String:
		return t.Kind().String(), nullable
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return "[]byte", false
		}
	}
	return "", false
}

// genField is one field of a generated struct.
type genField struct {
	goName, goType, column string
}

type genQuery struct {
	q           *namedQuery
	params      []genField // struct fields, or the single value
	scalarParam bool
	row         []genField
	scalarRow   bool
}

// toolGen is "db gen --out <file.go> [--package name] [--check]".
func (d *DB) toolGen(ctx context.Context, args []string, out io.Writer) error {
	var file, pkg string
	check := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--out", "--package":
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a value", args[i])
			}
			if args[i] == "--out" {
				file = args[i+1]
			} else {
				pkg = args[i+1]
			}
			i++
		case "--check":
			check = true
		default:
			return fmt.Errorf("unknown argument %s; usage: db gen --out <file.go> [--package name] [--check]", args[i])
		}
	}
	if file == "" || !strings.HasSuffix(file, ".go") {
		return errors.New("usage: db gen --out <file.go> [--package name] [--check]")
	}
	if pkg == "" {
		abs, err := filepath.Abs(filepath.Dir(file))
		if err != nil {
			return err
		}
		pkg = filepath.Base(abs)
	}
	src, warnings, err := d.GenerateQueryCode(ctx, pkg)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		fmt.Fprintln(out, "warning:", w)
	}
	if check {
		old, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(old, src) {
			return fmt.Errorf("%s is not up to date with the query files: run graft db gen --out %s", file, file)
		}
		fmt.Fprintf(out, "%s is up to date (%d queries)\n", file, len(d.Queries()))
		return nil
	}
	if err := os.WriteFile(file, src, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "wrote %s (%d queries); run graft generate for their reflection-free codecs\n", file, len(d.Queries()))
	return nil
}

// GenerateQueryCode returns the Go source of the named queries' types and
// declarations for package pkg, and warnings about what it could not infer.
//
// Experimental: named queries may change in a minor release.
func (d *DB) GenerateQueryCode(ctx context.Context, pkg string) ([]byte, []string, error) {
	cat, err := d.readCatalog(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("db gen: reading the schema: %w", err)
	}
	d.namedMu.RLock()
	qs := make([]*namedQuery, 0, len(d.namedQs))
	for _, q := range d.namedQs {
		qs = append(qs, q)
	}
	d.namedMu.RUnlock()
	sort.Slice(qs, func(i, j int) bool { return qs[i].Name < qs[j].Name })
	var warnings []string
	var gens []genQuery
	for _, q := range qs {
		g, ws, err := d.genQuery(ctx, q, cat)
		if err != nil {
			return nil, nil, fmt.Errorf("db gen: query %s (%s:%d): %w", q.Name, q.File, q.Line, err)
		}
		warnings = append(warnings, ws...)
		gens = append(gens, g)
	}
	src, err := renderQueryCode(pkg, gens)
	return src, warnings, err
}

func (d *DB) genQuery(ctx context.Context, q *namedQuery, cat *catalog) (genQuery, []string, error) {
	g := genQuery{q: q}
	var warnings []string
	tables := referencedTables(q.parsedQuery, cat)
	// Parameters.
	pgTypes := map[string]string{}
	if d.dialect.Name() == "postgres" {
		pgTypes = d.pgParamTypes(ctx, q)
	}
	ctxCols := paramColumns(q.parsedQuery, tables, cat)
	for _, p := range q.Params {
		if p.Name == TenantParam {
			continue
		}
		f := genField{goName: goFieldName(p.Name), column: p.Name}
		list := paramIsList(q.parsedQuery, p.Name)
		switch {
		case q.ParamTypes[p.Name] != "":
			f.goType = q.ParamTypes[p.Name]
		case pgTypes[p.Name] != "":
			f.goType = pgTypes[p.Name]
		case ctxCols[p.Name].dbType != "":
			cc := ctxCols[p.Name]
			f.goType = goTypeOf(d.dialect.Name(), cc.dbType)
		case isLimitParam(q.parsedQuery, p.Name):
			f.goType = "int"
		}
		if f.goType == "" {
			f.goType = "any"
			warnings = append(warnings, fmt.Sprintf("%s: the type of :%s could not be inferred: add -- graft: types(%s=<GoType>)", q.Name, p.Name, p.Name))
		}
		if cc, ok := ctxCols[p.Name]; ok && q.ParamTypes[p.Name] == "" && !cc.notNull && !list &&
			writesColumn(q.parsedQuery, p.Name) && !nilable(f.goType) {
			f.goType = "*" + f.goType // a nullable column written from this parameter: nil is NULL
		}
		if list && !strings.HasPrefix(f.goType, "[]") {
			f.goType = "[]" + f.goType
		}
		g.params = append(g.params, f)
	}
	if len(g.params) == 1 && q.Kind != KindCopyFrom {
		g.scalarParam = true
	}
	// Result columns.
	if q.Kind != KindOne && q.Kind != KindMany {
		return g, warnings, nil
	}
	sql, err := q.sampleSQL(nil)
	if err != nil {
		return g, warnings, err
	}
	outer := outerJoined(q.parsedQuery, tables)
	cols, err := d.describeColumns(ctx, sql, q)
	if errors.Is(err, errNotDescribed) {
		// A statement with RETURNING is never run (even rolled back, it
		// would advance sequences and fire triggers): its RETURNING list
		// is read against the catalog instead.
		row, ws, err := returningRow(q, tables, cat, d.dialect.Name())
		if err != nil {
			return g, warnings, err
		}
		g.row, warnings = row, append(warnings, ws...)
		cols = nil
	} else if err != nil {
		return g, warnings, fmt.Errorf("describing the result: %w", err)
	}
	for _, c := range cols {
		name := strings.ToLower(c.Name())
		f := genField{goName: goFieldName(name), column: name}
		nullable := true
		if cc, ok := columnSource(name, tables, cat); ok {
			f.goType = goTypeOf(d.dialect.Name(), cc.dbType)
			nullable = !cc.notNull || outer[cc.table]
		}
		if f.goType == "" {
			if et, notNull, ok := exprType(q.parsedQuery, name, tables, cat, d.dialect.Name()); ok {
				f.goType, nullable = et, !notNull
			}
		}
		if f.goType == "" {
			st, null := goTypeOfScan(c.ScanType())
			f.goType = st
			if f.goType == "" {
				f.goType = goTypeOf(d.dialect.Name(), c.DatabaseTypeName())
			}
			if n, ok := c.Nullable(); ok {
				nullable = n
			} else {
				nullable = null || !isCount(name)
			}
		}
		g.row = append(g.row, finishColumn(q, f, nullable, &warnings))
	}
	if len(g.row) == 1 {
		g.scalarRow = true
	}
	return g, warnings, nil
}

// finishColumn applies the annotations and the nullability to a result
// column: a nullable column is a pointer (a slice or any already holds nil).
func finishColumn(q *namedQuery, f genField, nullable bool, warnings *[]string) genField {
	if slicesHas(q.NotNull, f.column) {
		nullable = false
	}
	if slicesHas(q.Nullable, f.column) {
		nullable = true
	}
	if f.goType == "" {
		f.goType = "any"
		*warnings = append(*warnings, fmt.Sprintf("%s: the type of column %s could not be inferred", q.Name, f.column))
	}
	if nullable && !nilable(f.goType) {
		f.goType = "*" + f.goType
	}
	return f
}

// returningRow types the RETURNING list of an INSERT, UPDATE or DELETE from
// the catalog: plain columns (with an optional alias) of the written table.
func returningRow(q *namedQuery, tables []string, cat *catalog, dialect string) ([]genField, []string, error) {
	text := stripLiterals(q.SQL)
	up := strings.ToUpper(text)
	at := -1
	for i := strings.Index(up, "RETURNING"); i >= 0; {
		at = i
		j := strings.Index(up[i+1:], "RETURNING")
		if j < 0 {
			break
		}
		i += j + 1
	}
	if at < 0 {
		return nil, nil, fmt.Errorf("a :%s statement needs a RETURNING list to have a row", q.Kind)
	}
	list := strings.TrimRight(strings.TrimSpace(text[at+len("RETURNING"):]), ";")
	var row []genField
	var warnings []string
	depth, start := 0, 0
	var items []string
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				items = append(items, list[start:i])
				start = i + 1
			}
		}
	}
	items = append(items, list[start:])
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "*" || strings.HasSuffix(it, ".*") {
			return nil, nil, fmt.Errorf("RETURNING * cannot be typed: name the columns")
		}
		expr, alias := it, ""
		if i := strings.LastIndex(strings.ToUpper(it), " AS "); i >= 0 {
			expr, alias = strings.TrimSpace(it[:i]), strings.TrimSpace(it[i+4:])
		}
		ident := strings.ToLower(strings.Trim(expr, "\"`"))
		if _, col, ok := strings.Cut(ident, "."); ok {
			ident = strings.Trim(col, "\"`")
		}
		name := strings.ToLower(strings.Trim(alias, "\"`"))
		if name == "" {
			name = ident
		}
		f := genField{goName: goFieldName(name), column: name}
		nullable := true
		if cc, ok := columnSource(ident, tables, cat); ok {
			f.goType, nullable = goTypeOf(dialect, cc.dbType), !cc.notNull
		}
		row = append(row, finishColumn(q, f, nullable, &warnings))
	}
	return row, warnings, nil
}

// exprType types a result column that is an expression, from the select
// list: COUNT is a non-NULL int64, SUM/MIN/MAX the type of their column
// (NULL on no rows), AVG a float64, an integer literal an int64.
func exprType(q *parsedQuery, name string, tables []string, cat *catalog, dialect string) (string, bool, bool) {
	for _, it := range selectList(q.SQL) {
		expr, alias := it, ""
		if i := strings.LastIndex(strings.ToUpper(it), " AS "); i >= 0 {
			expr, alias = strings.TrimSpace(it[:i]), strings.ToLower(strings.Trim(strings.TrimSpace(it[i+4:]), "\"`"))
		}
		if alias != name && strings.ToLower(expr) != name {
			continue
		}
		up := strings.ToUpper(expr)
		fn, arg, ok := strings.Cut(up, "(")
		if !ok {
			if expr != "" && strings.Trim(expr, "0123456789") == "" {
				return "int64", true, true
			}
			return "", false, false
		}
		arg = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(expr[len(fn)+1:]), ")"))
		if _, col, ok := strings.Cut(arg, "."); ok {
			arg = col
		}
		switch strings.TrimSpace(fn) {
		case "COUNT":
			return "int64", true, true
		case "AVG":
			return "float64", false, true
		case "SUM", "MIN", "MAX":
			if cc, ok := columnSource(strings.Trim(arg, "\"` "), tables, cat); ok {
				if gt := goTypeOf(dialect, cc.dbType); gt != "" {
					return gt, false, true
				}
			}
		}
		return "", false, false
	}
	return "", false, false
}

// selectList is the items of the outermost select list of sql.
func selectList(sql string) []string {
	text := stripLiterals(sql)
	up := strings.ToUpper(text)
	start := strings.Index(up, "SELECT")
	if start < 0 {
		return nil
	}
	var items []string
	depth, from := 0, start+len("SELECT")
	for i := from; i < len(text); i++ {
		switch text[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				items = append(items, strings.TrimSpace(text[from:i]))
				from = i + 1
			}
		}
		if depth == 0 && i+6 <= len(up) && up[i:i+4] == "FROM" && (i == 0 || !isIdentPart(up[i-1])) && !isIdentPart(up[i+4]) {
			return append(items, strings.TrimSpace(text[from:i]))
		}
	}
	return append(items, strings.TrimSpace(strings.TrimRight(text[from:], "; \n")))
}

func isCount(name string) bool { return name == "count" || strings.HasPrefix(name, "count_") }

func nilable(goType string) bool {
	return strings.HasPrefix(goType, "[]") || strings.HasPrefix(goType, "*") || goType == "any" || goType == "json.RawMessage"
}

func slicesHas(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// referencedTables are the catalog tables a query names.
func referencedTables(q *parsedQuery, cat *catalog) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range q.words {
		if _, ok := cat.byTable[w]; ok && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// columnSource is the one column of the referenced tables with this name.
func columnSource(name string, tables []string, cat *catalog) (catColumn, bool) {
	var found []catColumn
	for _, t := range tables {
		if c, ok := cat.byTable[t][name]; ok {
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		return catColumn{}, false
	}
	for _, c := range found[1:] { // the same name in several tables: only if they agree
		if c.dbType != found[0].dbType {
			return catColumn{}, false
		}
		if !c.notNull {
			found[0].notNull = false
		}
	}
	return found[0], true
}

// outerJoined marks the tables on the nullable side of an outer join: every
// table but the first after FROM for LEFT JOIN, every table for RIGHT and
// FULL joins.
func outerJoined(q *parsedQuery, tables []string) map[string]bool {
	words := q.words
	left, all := false, false
	for i, w := range words {
		if (w == "left") && i+1 < len(words) && (words[i+1] == "join" || words[i+1] == "outer") {
			left = true
		}
		if (w == "right" || w == "full") && i+1 < len(words) && (words[i+1] == "join" || words[i+1] == "outer") {
			all = true
		}
	}
	out := map[string]bool{}
	if !left && !all {
		return out
	}
	first := ""
	for i, w := range words {
		if w == "from" && i+1 < len(words) {
			first = words[i+1]
			break
		}
	}
	for _, t := range tables {
		if all || t != first {
			out[t] = true
		}
	}
	return out
}

// paramColumns finds, for each parameter, the column it is compared with,
// inserted into or assigned to.
func paramColumns(q *parsedQuery, tables []string, cat *catalog) map[string]catColumn {
	out := map[string]catColumn{}
	lookup := func(ident string) (catColumn, bool) {
		ident = strings.ToLower(strings.Trim(ident, "\"`"))
		if tbl, col, ok := strings.Cut(ident, "."); ok {
			if c, ok := cat.byTable[strings.Trim(tbl, "\"`")][strings.Trim(col, "\"`")]; ok {
				return c, true
			}
			ident = strings.Trim(col, "\"`")
		}
		return columnSource(ident, tables, cat)
	}
	// INSERT INTO t (a, b) VALUES (:x, :y): by position.
	upper := strings.ToUpper(q.SQL)
	if strings.HasPrefix(strings.TrimSpace(upper), "INSERT") {
		if cols, vals, ok := insertLists(q); ok && len(cols) == len(vals) {
			for i, v := range vals {
				if strings.HasPrefix(v, ":") {
					if c, ok := lookup(cols[i]); ok {
						out[strings.ToLower(v[1:])] = c
					}
				}
			}
		}
	}
	// col <op> :p, :p <op> col, col IN (:p), SET col = :p.
	for i, part := range q.parts {
		if part.param == "" || out[part.param].dbType != "" {
			continue
		}
		if i > 0 {
			if id := trailingIdent(q.parts[i-1].text); id != "" {
				if c, ok := lookup(id); ok {
					out[part.param] = c
					continue
				}
			}
		}
		if i+1 < len(q.parts) {
			if id := leadingIdent(q.parts[i+1].text); id != "" {
				if c, ok := lookup(id); ok {
					out[part.param] = c
				}
			}
		}
	}
	return out
}

var compareOps = []string{"<>", "!=", "<=", ">=", "=", "<", ">"}

// trailingIdent is the identifier before "<op>" or "IN (" at the end of s.
func trailingIdent(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	up := strings.ToUpper(s)
	switch {
	case strings.HasSuffix(up, "IN ("), strings.HasSuffix(up, "IN("):
		s = strings.TrimRight(s[:strings.LastIndex(up, "IN")], " \t\r\n")
	case strings.HasSuffix(up, " LIKE"), strings.HasSuffix(up, " ILIKE"):
		s = strings.TrimRight(s[:strings.LastIndex(up, " ")], " \t\r\n")
	default:
		found := false
		for _, op := range compareOps {
			if strings.HasSuffix(s, op) {
				s, found = strings.TrimRight(strings.TrimSuffix(s, op), " \t\r\n"), true
				break
			}
		}
		if !found {
			return ""
		}
	}
	i := len(s)
	for i > 0 && (isIdentPart(s[i-1]) || s[i-1] == '.' || s[i-1] == '"' || s[i-1] == '`') {
		i--
	}
	return s[i:]
}

// leadingIdent is the identifier after "<op>" at the start of s.
func leadingIdent(s string) string {
	s = strings.TrimLeft(s, " \t\r\n")
	found := false
	for _, op := range compareOps {
		if strings.HasPrefix(s, op) {
			s, found = strings.TrimLeft(strings.TrimPrefix(s, op), " \t\r\n"), true
			break
		}
	}
	if !found {
		return ""
	}
	i := 0
	for i < len(s) && (isIdentPart(s[i]) || s[i] == '.' || s[i] == '"' || s[i] == '`') {
		i++
	}
	return s[:i]
}

// insertLists returns the column list and the VALUES items of an INSERT,
// parameters written as ":name". Items are split at top-level commas, so
// function calls and literals inside a value stay whole.
func insertLists(q *parsedQuery) (cols, vals []string, ok bool) {
	var b strings.Builder
	for _, p := range q.parts {
		if p.param != "" {
			b.WriteString(":" + p.param)
		} else {
			b.WriteString(p.text)
		}
	}
	s := b.String()
	up := strings.ToUpper(s)
	vi := strings.Index(up, "VALUES")
	open := strings.IndexByte(s, '(')
	if vi < 0 || open < 0 || open > vi {
		return nil, nil, false
	}
	cols, end, ok := splitTuple(s, open, q.backslash)
	if !ok || end > vi {
		return nil, nil, false
	}
	vOpen := strings.IndexByte(s[vi:], '(')
	if vOpen < 0 {
		return nil, nil, false
	}
	vals, _, ok = splitTuple(s, vi+vOpen, q.backslash)
	return cols, vals, ok
}

// splitTuple splits the parenthesised list that opens at s[open] into its
// top-level items (trimmed), skipping literals and nested parentheses; end
// is the index of its closing parenthesis.
func splitTuple(s string, open int, backslash bool) (items []string, end int, ok bool) {
	depth, start := 0, open+1
	for i := open; i < len(s); i++ {
		switch c := s[i]; c {
		case '\'', '"', '`':
			for i++; i < len(s) && s[i] != c; i++ {
				if c == '\'' && backslash && s[i] == '\\' {
					i++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return append(items, strings.TrimSpace(s[start:i])), i, true
			}
		case ',':
			if depth == 1 {
				items = append(items, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	return nil, 0, false
}

func paramIsList(q *parsedQuery, name string) bool {
	for i, p := range q.parts {
		if p.param == name && insideIn(q.parts, i) {
			return true
		}
	}
	return false
}

func isLimitParam(q *parsedQuery, name string) bool {
	for i, p := range q.parts {
		if p.param == name && i > 0 {
			up := strings.ToUpper(strings.TrimRight(q.parts[i-1].text, " \t\r\n"))
			if strings.HasSuffix(up, "LIMIT") || strings.HasSuffix(up, "OFFSET") {
				return true
			}
		}
	}
	return false
}

// writesColumn reports a parameter written into a column (INSERT or SET),
// not compared with it.
func writesColumn(q *parsedQuery, name string) bool {
	op := operation(q.SQL)
	if op == "INSERT" {
		return true
	}
	if op != "UPDATE" {
		return false
	}
	for i, p := range q.parts {
		if p.param != name || i == 0 {
			continue
		}
		before := strings.ToUpper(q.parts[i-1].text)
		if set := strings.LastIndex(before, " SET "); set >= 0 && !strings.Contains(before[set:], " WHERE ") {
			return true
		}
	}
	return false
}

// pgParamTypes asks Postgres for the parameter types: PREPARE, then read
// pg_prepared_statements, on one connection.
func (d *DB) pgParamTypes(ctx context.Context, q *namedQuery) map[string]string {
	out := map[string]string{}
	sql, err := q.sampleSQL(nil)
	if err != nil {
		return out
	}
	_, order := q.render(q.parts, nil, nil)
	conn, err := d.pool.Conn(ctx)
	if err != nil {
		return out
	}
	defer conn.Close()
	name := "graft_gen_" + strings.ToLower(q.Name)
	if _, err := conn.ExecContext(ctx, "PREPARE "+name+" AS "+sql); err != nil {
		return out // the types cannot be determined: the heuristics take over
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "DEALLOCATE "+name) }()
	var types string
	if err := conn.QueryRowContext(ctx, "SELECT parameter_types::text FROM pg_prepared_statements WHERE name = $1", name).Scan(&types); err != nil {
		return out
	}
	list := strings.Split(strings.Trim(types, "{}"), ",")
	for i, key := range order {
		if i >= len(list) {
			break
		}
		param, _, _ := strings.Cut(key, "#")
		t := strings.Trim(strings.TrimSpace(list[i]), `"`)
		if gt := goTypeOf("postgres", pgRegtype(t)); gt != "" && out[param] == "" {
			out[param] = gt
		}
	}
	return out
}

// pgRegtype turns a regtype name ("bigint[]", "timestamp with time zone")
// into the names goTypeOf knows.
func pgRegtype(t string) string {
	if strings.HasSuffix(t, "[]") {
		return "_" + map[string]string{"bigint": "int8", "integer": "int4", "smallint": "int2", "text": "text",
			"character varying": "varchar", "uuid": "uuid", "boolean": "bool", "double precision": "float8"}[strings.TrimSuffix(t, "[]")]
	}
	return t
}

// goFieldName is an exported Go name for a column or parameter: snake_case
// to CamelCase with Go's initialisms (user_id -> UserID).
func goFieldName(s string) string {
	initialisms := map[string]string{"id": "ID", "ids": "IDs", "url": "URL", "uri": "URI", "api": "API", "http": "HTTP", "json": "JSON",
		"uuid": "UUID", "ip": "IP", "sql": "SQL", "html": "HTML", "xml": "XML", "tls": "TLS", "ttl": "TTL", "cpu": "CPU", "db": "DB"}
	var b strings.Builder
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return r == '_' || r == ' ' || r == '-' }) {
		if v, ok := initialisms[strings.ToLower(w)]; ok {
			b.WriteString(v)
			continue
		}
		b.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	out := b.String()
	if out == "" || !isIdentStart(out[0]) {
		out = "X" + out
	}
	return out
}

func renderQueryCode(pkg string, gens []genQuery) ([]byte, error) {
	var body bytes.Buffer
	uses := map[string]bool{}
	note := func(t string) {
		switch {
		case strings.Contains(t, "time."):
			uses["time"] = true
		case strings.Contains(t, "json."):
			uses["encoding/json"] = true
		}
	}
	field := func(f genField) string {
		note(f.goType)
		tag := ""
		if snake(f.goName) != f.column {
			tag = fmt.Sprintf(" `db:%q`", f.column)
		}
		return fmt.Sprintf("\t%s %s%s\n", f.goName, f.goType, tag)
	}
	for _, g := range gens {
		q := g.q
		paramT := "db.NoParams"
		switch {
		case g.scalarParam:
			paramT = g.params[0].goType
			note(paramT)
		case len(g.params) > 0:
			paramT = q.Name + "Params"
			fmt.Fprintf(&body, "// %s are the parameters of %s.\ntype %s struct {\n", paramT, q.Name, paramT)
			for _, f := range g.params {
				body.WriteString(field(f))
			}
			body.WriteString("}\n\n")
		}
		rowT := ""
		if q.Kind == KindOne || q.Kind == KindMany {
			if g.scalarRow {
				rowT = g.row[0].goType
				note(rowT)
			} else {
				rowT = q.Name + "Row"
				fmt.Fprintf(&body, "// %s is a row of %s.\ntype %s struct {\n", rowT, q.Name, rowT)
				for _, f := range g.row {
					body.WriteString(field(f))
				}
				body.WriteString("}\n\n")
			}
		}
		doc := strings.TrimSpace(q.Doc)
		if doc == "" {
			doc = "is the query " + q.Name + "."
		}
		for i, l := range strings.Split(doc, "\n") {
			if i == 0 && !strings.HasPrefix(l, q.Name+" ") {
				fmt.Fprintf(&body, "// %s %s\n", q.Name, lowerFirst(l))
			} else {
				fmt.Fprintf(&body, "// %s\n", l)
			}
		}
		fmt.Fprintf(&body, "//\n// It is :%s in %s:%d.\n", q.Kind, q.File, q.Line)
		switch q.Kind {
		case KindOne:
			fmt.Fprintf(&body, "var %s = db.One[%s, %s](%q)\n\n", q.Name, paramT, rowT, q.Name)
		case KindMany:
			fmt.Fprintf(&body, "var %s = db.Many[%s, %s](%q)\n\n", q.Name, paramT, rowT, q.Name)
		case KindCopyFrom:
			fmt.Fprintf(&body, "var %s = db.CopyFrom[%s](%q)\n\n", q.Name, paramT, q.Name)
		default:
			fmt.Fprintf(&body, "var %s = db.Exec[%s](%q)\n\n", q.Name, paramT, q.Name)
		}
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by graft db gen. DO NOT EDIT.\n\npackage %s\n\nimport (\n", pkg)
	for _, imp := range []string{"encoding/json", "time"} {
		if uses[imp] {
			fmt.Fprintf(&out, "\t%q\n", imp)
		}
	}
	out.WriteString("\n\t\"github.com/Octophyn/graft/db\"\n)\n\n")
	out.Write(body.Bytes())
	src, err := format.Source(out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("db gen: the generated code does not format: %w\n%s", err, out.String())
	}
	return src, nil
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	if len(s) > 1 && s[1] >= 'A' && s[1] <= 'Z' { // an initialism: keep it
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}
