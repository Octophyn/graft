package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// Regression tests for the security review of named queries.

func scanOK(t *testing.T, sql string, backslash bool) scanned {
	t.Helper()
	sc, err := scanSQL(sql, backslash)
	if err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
	return sc
}

func paramNames(sc scanned) string {
	var out []string
	for _, p := range sc.params {
		out = append(out, p.Name)
	}
	return strings.Join(out, ",")
}

// Backslash escapes count only where the database honours them: MySQL, and
// Postgres's E'...' strings. Elsewhere 'C:\' ends at its quote.
func TestScannerFollowsTheDialectsStrings(t *testing.T) {
	sql := `SELECT a FROM t WHERE p = 'C:\' AND b = ' :hidden ' AND c = :real`
	if got := paramNames(scanOK(t, sql, false)); got != "real" {
		t.Errorf("standard SQL: %q", got)
	}
	my := `SELECT a FROM t WHERE p = 'it\'s :hidden' AND c = :real`
	if got := paramNames(scanOK(t, my, true)); got != "real" {
		t.Errorf("MySQL: %q", got)
	}
	pg := `SELECT a FROM t WHERE p = E'it\'s :hidden' AND c = :real`
	if got := paramNames(scanOK(t, pg, false)); got != "real" {
		t.Errorf("E-string: %q", got)
	}
	// Identifiers are read the same way: a table after a tricky literal is seen.
	words := scanOK(t, `SELECT id FROM products p WHERE p.label <> 'a\'b' AND p.id IN (SELECT product_id FROM orders)`, true).words
	if !containsWord(words, "orders") {
		t.Errorf("MySQL words miss orders: %v", words)
	}
	words = scanOK(t, `SELECT $$it's$$, x FROM "Other"."Orders" o JOIN other.orders o2 ON true`, false).words
	if !containsWord(words, "orders") || !containsWord(words, "other") {
		t.Errorf("quoted and schema-qualified names: %v", words)
	}
	if _, err := scanSQL(`SELECT 1; DELETE FROM t`, false); err == nil {
		t.Error("a second statement is refused")
	}
	if _, err := scanSQL(`SELECT ';' FROM t -- a ; here`, false); err != nil {
		t.Errorf("a ; in a literal or comment is fine: %v", err)
	}
}

func startupError(t *testing.T, schema, queries string) string {
	t.Helper()
	d := newDB(t, MigrationSet{})
	exec(t, d, nqSchema)
	if schema != "" {
		exec(t, d, schema)
	}
	if err := d.LoadQueries(fstest.MapFS{"q/x.sql": {Data: []byte(queries)}}, "q"); err != nil {
		return err.Error()
	}
	if err := d.verifyQueries(context.Background()); err != nil {
		return err.Error()
	}
	return ""
}

// Each tenant-scoped table needs its own tenant_id = :tenant; :tenant used
// elsewhere, assigned in SET, or hidden in a literal does not count.
func TestTenantCheckNeedsAFilterPerTable(t *testing.T) {
	const items = `CREATE TABLE items (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, order_id INTEGER);
CREATE VIEW order_view AS SELECT id, tenant_id, customer FROM orders;`
	for name, c := range map[string]struct {
		sql    string
		refuse bool
	}{
		"filtered":            {`SELECT id FROM orders WHERE tenant_id = :tenant`, false},
		"filter on the right": {`SELECT id FROM orders o WHERE :tenant = o.tenant_id`, false},
		"quoted column":       {`SELECT id FROM orders o WHERE o."tenant_id" = :tenant`, false},
		"insert":              {`INSERT INTO orders (tenant_id, customer, total) VALUES (:tenant, :c, 1)`, false},
		"two tables, two":     {`SELECT o.id FROM orders o JOIN items i ON i.order_id = o.id AND i.tenant_id = :tenant WHERE o.tenant_id = :tenant`, false},
		"no tenant":           {`SELECT id FROM orders`, true},
		"tenant compared":     {`SELECT id FROM orders WHERE :tenant = :tenant`, true},
		"tenant selected":     {`SELECT :tenant AS t, id FROM orders`, true},
		"tenant assigned":     {`UPDATE orders SET tenant_id = :tenant WHERE id = :id`, true},
		"two tables, one":     {`SELECT o.id FROM orders o JOIN items i ON i.order_id = o.id WHERE o.tenant_id = :tenant`, true},
		"view":                {`SELECT id FROM order_view`, true},
		"in a literal":        {`SELECT customer FROM orders WHERE customer <> 'C:\' AND tenant_id <> ' :tenant ' -- it's`, true},
		"spans on purpose":    {"-- graft: tenant=off\nSELECT COUNT(*) FROM orders", false},
	} {
		msg := startupError(t, items, "-- name: X :many\n"+c.sql+";\n")
		refused := strings.Contains(msg, "tenant-scoped")
		if refused != c.refuse {
			t.Errorf("%s: refused=%v, want %v: %s", name, refused, c.refuse, msg)
		}
	}
}

func TestReadonlyRefusesWritingQueries(t *testing.T) {
	for _, sql := range []string{
		`WITH d AS (DELETE FROM orders WHERE tenant_id = :tenant RETURNING id) SELECT id FROM d`,
		`SELECT id FROM orders WHERE tenant_id = :tenant FOR UPDATE`,
	} {
		msg := startupError(t, "", "-- name: X :many\n-- graft: readonly\n"+sql+";\n")
		if !strings.Contains(msg, "marked readonly but contains") {
			t.Errorf("%s: %s", sql, msg)
		}
	}
}

type nqExclude struct {
	IDs []int64 `db:"ids"`
}

var (
	nqExcluding = Many[nqExclude, string]("NqExcluding")
	nqIncluding = Many[nqExclude, string]("NqIncluding")
	nqImportLit = CopyFrom[nqNewOrder]("NqImportLiteral")
)

// An empty NOT IN excludes nothing; an empty IN matches nothing; a list
// longer than a statement can carry is refused before it reaches the
// database; a ) inside a literal does not end a :copyfrom row.
func TestListsAtTheirEdges(t *testing.T) {
	d, err := namedDB(t, nqQueries+`
-- name: NqExcluding :many
SELECT customer FROM orders WHERE tenant_id = :tenant AND id NOT IN (:ids) ORDER BY customer;

-- name: NqIncluding :many
SELECT customer FROM orders WHERE tenant_id = :tenant AND id IN (:ids) ORDER BY customer;

-- name: NqImportLiteral :copyfrom
INSERT INTO orders (tenant_id, customer, total, note) VALUES (:tenant, :customer, :total, COALESCE(:note, ')'));
`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := graft.WithTenant(context.Background(), "acme")
	if n, err := nqImportLit.Run(ctx, d, []nqNewOrder{{Customer: "ada", Total: 1}, {Customer: "bob", Total: 2}, {Customer: "cy", Total: 3}}); err != nil || n != 3 {
		t.Fatalf("copy with a ) literal: %d %v", n, err)
	}
	var note string
	if err := d.QueryRow(ctx, "SELECT note FROM orders WHERE customer = 'bob'").Scan(&note); err != nil || note != ")" {
		t.Fatalf("note: %q %v", note, err)
	}
	if got, err := nqExcluding.Run(ctx, d, nqExclude{}); err != nil || strings.Join(got, ",") != "ada,bob,cy" {
		t.Fatalf("NOT IN (): %v %v", got, err)
	}
	if got, err := nqIncluding.Run(ctx, d, nqExclude{}); err != nil || len(got) != 0 {
		t.Fatalf("IN (): %v %v", got, err)
	}
	if got, err := nqExcluding.Run(ctx, d, nqExclude{IDs: []int64{1}}); err != nil || strings.Join(got, ",") != "bob,cy" {
		t.Fatalf("NOT IN (1): %v %v", got, err)
	}
	huge := make([]int64, maxParams("sqlite")+1)
	_, err = nqIncluding.Run(ctx, d, nqExclude{IDs: huge})
	var e *errs.Error
	if !errors.As(err, &e) || e.Code != "TOO_MANY_VALUES" || e.HTTPStatus != 400 {
		t.Fatalf("too long a list: %v", err)
	}
}

// A comment block right above a header documents that query; it is not the
// end of the previous query's SQL (where its ; would read as a second
// statement).
func TestDocCommentsBetweenQueries(t *testing.T) {
	qs, err := parseQueryFile("f.sql", `-- First doc.
-- name: A :many
SELECT 1 WHERE x = :x;

-- Second doc,
-- two lines.
-- name: B :one
SELECT 2; -- trailing note

-- name: C :exec
DELETE FROM t WHERE id = :id;
-- loose comment

`)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ name, doc, sql string }{
		{"A", "First doc.", "SELECT 1 WHERE x = :x"},
		{"B", "Second doc,\ntwo lines.", "SELECT 2"},
		{"C", "", "DELETE FROM t WHERE id = :id"},
	}
	for i, w := range want {
		if qs[i].Name != w.name || qs[i].Doc != w.doc || qs[i].SQL != w.sql {
			t.Errorf("%s: doc %q sql %q, want %q %q", qs[i].Name, qs[i].Doc, qs[i].SQL, w.doc, w.sql)
		}
	}
}

func TestTrimSQLTail(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT 1;":                        "SELECT 1",
		"SELECT 1 ; -- note\n/* more */\n": "SELECT 1",
		"SELECT ';' -- x":                  "SELECT ';'",
		"SELECT $$ ; -- $$;":               "SELECT $$ ; -- $$",
		"SELECT 'a''b';;":                  "SELECT 'a''b'",
		"SELECT \"--\" FROM t":             "SELECT \"--\" FROM t",
		"SELECT 1; DELETE FROM t":          "SELECT 1; DELETE FROM t",
	} {
		if got := trimSQLTail(in, false); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	if got := trimSQLTail(`SELECT 'it\'s;' -- x`, true); got != `SELECT 'it\'s;'` {
		t.Errorf("MySQL escapes: %q", got)
	}
}
