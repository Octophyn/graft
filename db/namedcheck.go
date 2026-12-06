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
			}
		}
		if t := touchedTenantTable(q.parsedQuery, tenantTables); t != "" && !q.UsesTenant() && !q.NoTenant {
			problems = append(problems, fmt.Errorf("%s uses the tenant-scoped table %s without :tenant: add `%s = :tenant` to its filter, or `-- graft: tenant=off` if it deliberately spans tenants", where, t, tenantColumnName))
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

// tenantTables lists the tables (lower-cased) that have the tenant column.
func (d *DB) tenantTables(ctx context.Context) (map[string]bool, error) {
	var query string
	switch d.dialect.Name() {
	case "postgres":
		query = "SELECT table_name FROM information_schema.columns WHERE column_name = '" + tenantColumnName + "' AND table_schema = current_schema()"
	case "mysql":
		query = "SELECT table_name FROM information_schema.columns WHERE column_name = '" + tenantColumnName + "' AND table_schema = DATABASE()"
	case "sqlite":
		query = "SELECT m.name FROM sqlite_master m JOIN pragma_table_info(m.name) p WHERE m.type = 'table' AND p.name = '" + tenantColumnName + "'"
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

// touchedTenantTable returns a tenant-scoped table the query names, or "".
// Names are matched as whole identifiers in the SQL text (outside strings and
// comments, which splitParams already separated from the parameters).
func touchedTenantTable(q *parsedQuery, tables map[string]bool) string {
	if len(tables) == 0 {
		return ""
	}
	for _, w := range sqlIdentifiers(q.SQL) {
		if tables[w] {
			return w
		}
	}
	return ""
}

// sqlIdentifiers lists the lower-cased words of sql outside string literals
// and comments, with quotes and schema prefixes removed.
func sqlIdentifiers(sql string) []string {
	var out []string
	n := len(sql)
	for i := 0; i < n; {
		c := sql[i]
		switch {
		case c == '\'':
			j := i + 1
			for j < n && !(sql[j] == '\'' && (j+1 >= n || sql[j+1] != '\'')) {
				if sql[j] == '\'' {
					j++
				}
				j++
			}
			i = j + 1
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				return out
			}
			i += end + 4
		case c == '"' || c == '`':
			j := strings.IndexByte(sql[i+1:], c)
			if j < 0 {
				return out
			}
			out = append(out, strings.ToLower(sql[i+1:i+1+j]))
			i += j + 2
		case isIdentStart(c):
			j := i
			for j < n && isIdentPart(sql[j]) {
				j++
			}
			out = append(out, strings.ToLower(sql[i:j]))
			i = j
		default:
			i++
		}
	}
	return out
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
