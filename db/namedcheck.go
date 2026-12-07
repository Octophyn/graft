package db

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// tenantColumnName is the column that marks a table as tenant-scoped for
// named queries: a query that reads or writes such a table must filter by :tenant
// (or say "-- graft: tenant=off").
const tenantColumnName = "tenant_id"

// verifyQueries checks every loaded named query against the database: it
// prepares the SQL (so a wrong table, column or syntax fails startup, not the
// first request), checks the declarations against the files, read-only
// queries for writes, and tenant-scoped tables for a :tenant filter. Every
// problem is reported, not only the first.
func (d *DB) verifyQueries(ctx context.Context) error {
	problems, n, err := d.queryProblems(ctx)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		lines := make([]string, len(problems))
		for i, p := range problems {
			lines[i] = p.Error()
		}
		return fmt.Errorf("db: %d named quer%s failed the startup check:\n  %s", len(problems),
			map[bool]string{true: "y", false: "ies"}[len(problems) == 1], strings.Join(lines, "\n  "))
	}
	if n > 0 {
		d.log.Info("named queries checked", "queries", n)
	}
	return nil
}

// queryProblems runs the startup checks and returns every problem, with the
// number of queries checked.
func (d *DB) queryProblems(ctx context.Context) ([]error, int, error) {
	d.namedMu.RLock()
	qs := make([]*namedQuery, 0, len(d.namedQs))
	for _, q := range d.namedQs {
		qs = append(qs, q)
	}
	d.namedMu.RUnlock()
	if len(qs) == 0 {
		return nil, 0, nil
	}
	sort.Slice(qs, func(i, j int) bool { return qs[i].Name < qs[j].Name })
	byName := map[string][]queryDecl{}
	for _, dc := range declarations() {
		byName[dc.name] = append(byName[dc.name], dc)
	}
	tenantTables, err := d.tenantTables(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("db: finding tenant-scoped tables: %w", err)
	}
	var problems []error
	for _, q := range qs {
		where := fmt.Sprintf("query %s (%s:%d)", q.Name, q.File, q.Line)
		sql, err := q.sampleSQL(byName[q.Name])
		if err != nil {
			if msg := strings.TrimPrefix(err.Error(), "db: "); strings.HasPrefix(msg, "query "+q.Name+" ") {
				problems = append(problems, errors.New(msg)) // it already says which query and where
			} else {
				problems = append(problems, fmt.Errorf("%s: %w", where, err))
			}
			continue
		}
		for _, dc := range byName[q.Name] {
			if !slicesContains(dc.kinds, q.Kind) {
				problems = append(problems, fmt.Errorf("%s is :%s but is declared as %s", where, q.Kind, declaredAs(dc.kinds[0])))
			}
		}
		if q.ReadOnly {
			if op := operation(sql); op != "SELECT" && op != "WITH" && op != "VALUES" && op != "TABLE" {
				problems = append(problems, fmt.Errorf("%s is marked readonly but is a %s", where, op))
			} else if w := writingWord(q.parsedQuery); w != "" {
				problems = append(problems, fmt.Errorf("%s is marked readonly but contains %s", where, strings.ToUpper(w)))
			}
		}
		if !q.NoTenant {
			if tables := touchedTenantTables(q.parsedQuery, tenantTables); len(tables) > 0 {
				if filters := tenantFilters(q.parsedQuery); filters < len(tables) {
					problems = append(problems, fmt.Errorf("%s uses the tenant-scoped table%s %s but has %d `%s = :tenant` condition%s: each tenant-scoped table needs one (in WHERE or ON, or the %s column of an INSERT), or `-- graft: tenant=off` if it deliberately spans tenants",
						where, map[bool]string{true: "s", false: ""}[len(tables) > 1], strings.Join(tables, ", "), filters, tenantColumnName,
						map[bool]string{true: "s", false: ""}[filters != 1], tenantColumnName))
				}
			}
		}
		st, err := d.pool.PrepareContext(ctx, sql)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", where, err))
			continue
		}
		_ = st.Close()
	}
	return problems, len(qs), nil
}

func slicesContains(ks []QueryKind, k QueryKind) bool {
	for _, x := range ks {
		if x == k {
			return true
		}
	}
	return false
}

// sampleSQL is the query as it would be sent, with one element in each IN
// list (the declaration's parameter type says which parameters are lists).
func (q *namedQuery) sampleSQL(ds []queryDecl) (string, error) {
	parts := q.parts
	if q.Kind == KindCopyFrom {
		parts = append(append(append([]sqlPart(nil), q.copyHead...), q.copyRow...), q.copyTail...)
	}
	if len(ds) == 0 {
		sql, _ := q.render(parts, nil, nil)
		return sql, nil
	}
	b, err := q.newBinder(ds[0].params, parts)
	if err != nil {
		return "", err
	}
	if !b.dynamic {
		return b.static, nil
	}
	lens := map[int]int{}
	for i := range b.inList {
		lens[i] = 1
	}
	sql, _ := q.render(parts, b.inList, lens)
	return sql, nil
}

// tenantTables lists the tables and views (lower-cased) that have the tenant
// column, in every schema (a same-named table elsewhere makes the check
// stricter, never looser).
func (d *DB) tenantTables(ctx context.Context) (map[string]bool, error) {
	var query string
	switch d.dialect.Name() {
	case "postgres":
		// Every schema, not only the current one: a table reached through the
		// search path or by a schema-qualified name is scoped too.
		query = "SELECT table_name FROM information_schema.columns WHERE column_name = '" + tenantColumnName + "' AND table_schema NOT IN ('pg_catalog', 'information_schema') AND table_schema NOT LIKE 'pg\\_%'"
	case "mysql":
		query = "SELECT table_name FROM information_schema.columns WHERE column_name = '" + tenantColumnName + "' AND table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')"
	case "sqlite":
		query = "SELECT m.name FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type IN ('table', 'view') AND p.name = '" + tenantColumnName + "'"
	default:
		return map[string]bool{}, nil // a dialect Graft does not know: no tenant check
	}
	rows, err := d.pool.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[strings.ToLower(n)] = true
	}
	return out, rows.Err()
}

// writingWord returns a keyword that makes a statement write (a data-modifying
// CTE, SELECT ... INTO, a locking read), or "". readonly is a static check of
// the query's words; it does not open a read-only transaction.
func writingWord(q *parsedQuery) string {
	for i, w := range q.words {
		switch w {
		case "insert", "update", "delete", "merge", "into", "truncate", "drop", "alter", "create", "grant", "lock", "call", "copy":
			if w == "update" && i > 0 && q.words[i-1] == "for" {
				return "for update"
			}
			return w
		case "share":
			if i > 0 && q.words[i-1] == "for" {
				return "for share"
			}
		}
	}
	return ""
}

// touchedTenantTables lists the tenant-scoped tables the query names.
func touchedTenantTables(q *parsedQuery, tables map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range q.words {
		if tables[w] && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// tenantFilters counts the places :tenant scopes a table: compared for
// equality with a tenant_id column (WHERE, ON; an assignment in SET does not
// count), or written to the tenant_id column of an INSERT.
func tenantFilters(q *parsedQuery) int {
	n := 0
	inSet := func(before string) bool {
		up := strings.ToUpper(before)
		set := strings.LastIndex(up, " SET ")
		return set >= 0 && !strings.Contains(up[set:], " WHERE ") && !strings.Contains(up[set:], " FROM ")
	}
	var prefix strings.Builder
	for i, p := range q.parts {
		if p.param != TenantParam {
			if p.param != "" {
				prefix.WriteString("?")
			} else {
				prefix.WriteString(p.text)
			}
			continue
		}
		before := prefix.String()
		after := ""
		if i+1 < len(q.parts) {
			after = q.parts[i+1].text
		}
		if col := eqColumnBefore(before); col == tenantColumnName && !inSet(before) {
			n++
		} else if col := eqColumnAfter(after); col == tenantColumnName {
			n++
		}
		prefix.WriteString("?")
	}
	if operation(q.SQL) == "INSERT" {
		if cols, vals, ok := insertLists(q); ok && len(cols) == len(vals) {
			for k, v := range vals {
				if v == ":"+TenantParam && unquoteIdent(cols[k]) == tenantColumnName {
					n++
				}
			}
		}
	}
	return n
}

// eqColumnBefore is the column in "<col> =" at the end of s (alias and
// quotes removed), or "" when s does not end in an equality.
func eqColumnBefore(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	if !strings.HasSuffix(s, "=") || strings.HasSuffix(s, "==") {
		return ""
	}
	s = strings.TrimSuffix(s, "=")
	if s != "" && strings.ContainsRune("<>!:", rune(s[len(s)-1])) {
		return ""
	}
	s = strings.TrimRight(s, " \t\r\n")
	i := len(s)
	for i > 0 && (isIdentPart(s[i-1]) || s[i-1] == '.' || s[i-1] == '"' || s[i-1] == '`') {
		i--
	}
	return unquoteIdent(s[i:])
}

// eqColumnAfter is the column in "= <col>" at the start of s.
func eqColumnAfter(s string) string {
	s = strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(s, "=") || strings.HasPrefix(s, "==") {
		return ""
	}
	s = strings.TrimLeft(s[1:], " \t\r\n")
	i := 0
	for i < len(s) && (isIdentPart(s[i]) || s[i] == '.' || s[i] == '"' || s[i] == '`') {
		i++
	}
	return unquoteIdent(s[:i])
}

// unquoteIdent is a column name without its table and quotes, lower-cased.
func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		s = s[i+1:]
	}
	return strings.ToLower(strings.Trim(s, "\"`"))
}

// declaredQueries is for graft db check: every declaration with whether a
// query of that name is loaded into d.
func (d *DB) declaredQueries() (missing []string, unused []string) {
	d.namedMu.RLock()
	defer d.namedMu.RUnlock()
	declared := map[string]bool{}
	loadedMu.Lock()
	for _, dc := range declarations() {
		declared[dc.name] = true
		if !loadedAnywhere[dc.name] { // a query of another datasource is not missing
			missing = append(missing, dc.name)
		}
	}
	loadedMu.Unlock()
	for n := range d.namedQs {
		if !declared[n] {
			unused = append(unused, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(unused)
	return missing, unused
}
