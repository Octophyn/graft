package db

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
)

// The "db check" tool command (graft db check): everything the startup check
// does, and what it cannot do without running the queries: every result
// column read against the declared row type, declarations without a query and
// queries without a declaration, and lint warnings. It runs each query in a
// transaction that is always rolled back (a SELECT wrapped in LIMIT 0, so no
// rows are read), against the configured database.

// QueryFinding is one result of graft db check.
//
// Experimental: named queries may change in a minor release.
type QueryFinding struct {
	Query    string `json:"query,omitempty"`
	Where    string `json:"where,omitempty"` // file:line
	Severity string `json:"severity"`        // error | warning
	Message  string `json:"message"`
}

// CheckQueries checks the named queries loaded into d and every declaration,
// against the database. It changes nothing.
//
// Experimental: named queries may change in a minor release.
func (d *DB) CheckQueries(ctx context.Context) ([]QueryFinding, error) {
	var out []QueryFinding
	add := func(q *namedQuery, sev, msg string) {
		f := QueryFinding{Severity: sev, Message: msg}
		if q != nil {
			f.Query, f.Where = q.Name, fmt.Sprintf("%s:%d", q.File, q.Line)
		}
		out = append(out, f)
	}
	problems, _, err := d.queryProblems(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range problems {
		out = append(out, QueryFinding{Severity: "error", Message: p.Error()})
	}
	missing, unused := d.declaredQueries()
	for _, n := range missing {
		out = append(out, QueryFinding{Query: n, Severity: "error",
			Message: fmt.Sprintf("query %s is declared (db.One, db.Many, db.Exec or db.CopyFrom) but no query file defines it", n)})
	}
	d.namedMu.RLock()
	qs := make([]*namedQuery, 0, len(d.namedQs))
	for _, q := range d.namedQs {
		qs = append(qs, q)
	}
	d.namedMu.RUnlock()
	sort.Slice(qs, func(i, j int) bool { return qs[i].Name < qs[j].Name })
	unusedSet := map[string]bool{}
	for _, n := range unused {
		unusedSet[n] = true
	}
	byName := map[string][]queryDecl{}
	for _, dc := range declarations() {
		byName[dc.name] = append(byName[dc.name], dc)
	}
	for _, q := range qs {
		if unusedSet[q.Name] {
			add(q, "warning", "no declaration uses this query (db.One, db.Many, db.Exec or db.CopyFrom)")
		}
		for _, w := range lintQuery(q.parsedQuery) {
			add(q, "warning", w)
		}
		if q.Kind != KindOne && q.Kind != KindMany {
			continue
		}
		sql, err := q.sampleSQL(byName[q.Name])
		if err != nil {
			continue // reported by the startup checks
		}
		cols, err := d.describeColumns(ctx, sql, q)
		if errors.Is(err, errNotDescribed) {
			continue // a statement with RETURNING: its columns are checked when it first runs
		}
		if err != nil {
			add(q, "warning", "the result columns could not be read: "+err.Error())
			continue
		}
		for _, dc := range byName[q.Name] {
			errs, warns := compareColumns(cols, dc.result)
			for _, msg := range errs {
				add(q, "error", msg)
			}
			for _, msg := range warns {
				add(q, "warning", msg)
			}
		}
	}
	return out, nil
}

// lintQuery returns warnings about a query's shape.
func lintQuery(q *parsedQuery) []string {
	var out []string
	words := sqlIdentifiers(q.SQL)
	text := strings.ToUpper(q.SQL)
	if strings.Contains(stripLiterals(text), "SELECT *") || strings.Contains(stripLiterals(text), ".*") {
		out = append(out, "SELECT * changes its columns when the table does: name the columns")
	}
	op := operation(q.SQL)
	if (op == "UPDATE" || op == "DELETE") && !containsWord(words, "where") {
		out = append(out, op+" without WHERE changes every row")
	}
	return out
}

// stripLiterals removes string literals, so a lint does not match inside one.
func stripLiterals(s string) string {
	var b strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			in = !in
			continue
		}
		if !in {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func containsWord(words []string, w string) bool {
	for _, x := range words {
		if x == w {
			return true
		}
	}
	return false
}

// errNotDescribed marks a query describeColumns does not run: a statement
// (INSERT ... RETURNING) would have side effects even when rolled back
// (sequences advance), so only reads are described.
var errNotDescribed = errors.New("not described")

// describeColumns returns the result columns of a read, by running it inside
// LIMIT 0 (no rows read), with every parameter NULL, in a transaction that is
// rolled back.
func (d *DB) describeColumns(ctx context.Context, sql string, q *namedQuery) ([]*stdsql.ColumnType, error) {
	switch operation(sql) {
	case "SELECT", "WITH", "VALUES", "TABLE":
	default:
		return nil, errNotDescribed
	}
	tx, err := d.pool.BeginTx(ctx, &stdsql.TxOptions{ReadOnly: d.dialect.Name() != "sqlite"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	args := make([]any, countPlaceholders(sql, q.qmark))
	rows, err := tx.QueryContext(ctx, "SELECT * FROM ("+sql+") graft_describe LIMIT 0", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rows.ColumnTypes()
}

// countPlaceholders is the number of arguments sql takes.
func countPlaceholders(sql string, qmark bool) int {
	if qmark {
		n := 0
		in := false
		for i := 0; i < len(sql); i++ {
			switch sql[i] {
			case '\'':
				in = !in
			case '?':
				if !in {
					n++
				}
			}
		}
		return n
	}
	max := 0
	for i := 0; i < len(sql); i++ {
		if sql[i] == '$' {
			j, v := i+1, 0
			for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
				v = v*10 + int(sql[j]-'0')
				j++
			}
			if v > max {
				max = v
			}
		}
	}
	return max
}

// compareColumns checks that the columns can be read into a T: errors for
// what would fail at run time, warnings for fields the query never fills.
func compareColumns(cols []*stdsql.ColumnType, t reflect.Type) (errs, warns []string) {
	if t == nil {
		return nil, nil
	}
	scalar := t.Kind() != reflect.Struct || t == timeType || reflect.PointerTo(t).Implements(scannerType)
	if scalar {
		if len(cols) != 1 {
			return []string{fmt.Sprintf("returns %d columns, but its row type %s holds one value: use a struct", len(cols), t)}, nil
		}
		return nil, nil
	}
	plan, err := planFor(t)
	if err != nil {
		return []string{err.Error()}, nil
	}
	var out []string
	got := map[string]bool{}
	for _, c := range cols {
		name := strings.ToLower(c.Name())
		got[name] = true
		if _, ok := plan.byName[name]; !ok {
			out = append(out, fmt.Sprintf("column %q has no field in %s (fields map to snake_case names or db:\"...\" tags)", c.Name(), t))
		}
	}
	var missing []string
	for _, col := range plan.cols {
		if !got[col.name] {
			missing = append(missing, t.Field(col.field).Name)
		}
	}
	if len(missing) > 0 {
		// Fields the query never fills stay at their zero value: fine for a
		// shared type, a forgotten column otherwise.
		warns = append(warns, fmt.Sprintf("%s has fields the query does not return, left at their zero value: %s", t, strings.Join(missing, ", ")))
	}
	return out, warns
}

// toolCheck is "db check [--json]".
func (d *DB) toolCheck(ctx context.Context, args []string, out io.Writer) error {
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		default:
			return fmt.Errorf("unknown argument %s; usage: db check [--json]", a)
		}
	}
	fs, err := d.CheckQueries(ctx)
	if err != nil {
		return err
	}
	errorsN := 0
	for _, f := range fs {
		if f.Severity == "error" {
			errorsN++
		}
	}
	if asJSON {
		if err := writeJSON(out, map[string]any{"queries": len(d.Queries()), "findings": fs}); err != nil {
			return err
		}
	} else {
		for _, f := range fs {
			where := ""
			if f.Where != "" {
				where = f.Query + " (" + f.Where + "): "
			}
			fmt.Fprintf(out, "%-7s %s%s\n", f.Severity, where, f.Message)
		}
		fmt.Fprintf(out, "%d named queries checked: %d error(s), %d warning(s)\n", len(d.Queries()), errorsN, len(fs)-errorsN)
	}
	if errorsN > 0 {
		return errors.New("named query check failed")
	}
	return nil
}
