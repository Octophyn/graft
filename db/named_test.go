package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/tracetest"
)

func TestParseQueryFile(t *testing.T) {
	src := `-- Orders of a customer.
-- Newest first.
-- name: ListOrdersP :many
-- graft: readonly, timeout=2s
SELECT id, 'a :not_param' AS s, data::jsonb, $$ :also_not $$ /* :nor_this */
FROM orders -- :nor_this_either
WHERE customer_id = :customer AND id IN (:ids) AND customer_id = :customer;

-- name: Touch :exec
-- graft: tenant=off
UPDATE orders SET seen = 1
`
	qs, err := parseQueryFile("orders.sql", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 2 {
		t.Fatalf("%d queries", len(qs))
	}
	q := qs[0]
	if q.Name != "ListOrdersP" || q.Kind != KindMany || q.Doc != "Orders of a customer.\nNewest first." || !q.ReadOnly || q.Timeout != 2*time.Second || q.Line != 3 {
		t.Fatalf("%+v", q.QueryInfo)
	}
	if len(q.Params) != 2 || q.Params[0].Name != "customer" || q.Params[0].Uses != 2 || q.Params[1].Name != "ids" {
		t.Fatalf("params outside strings, comments, dollar bodies and casts: %+v", q.Params)
	}
	if strings.HasSuffix(q.SQL, ";") || !qs[1].NoTenant || qs[1].Kind != KindExec {
		t.Fatalf("%+v", qs[1].QueryInfo)
	}

	for name, bad := range map[string]string{
		"no header":        "SELECT 1",
		"bad header":       "-- name: X\nSELECT 1",
		"bad kind":         "-- name: X :some\nSELECT 1",
		"bad name":         "-- name: 1x :one\nSELECT 1",
		"empty":            "-- name: X :one\n",
		"positional":       "-- name: X :one\nSELECT $1",
		"unterminated":     "-- name: X :one\nSELECT 'oops",
		"bad annotation":   "-- name: X :one\n-- graft: fast\nSELECT 1",
		"bad timeout":      "-- name: X :one\n-- graft: timeout=soon\nSELECT 1",
		"unknown tenant":   "-- name: X :one\n-- graft: tenant=on\nSELECT 1",
		"unterminated dol": "-- name: X :one\nSELECT $tag$ body",
	} {
		if _, err := parseQueryFile("f.sql", bad); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := loadQueryFiles(fstest.MapFS{
		"q/a.sql": {Data: []byte("-- name: Same :one\nSELECT 1")},
		"q/b.sql": {Data: []byte("-- name: Same :one\nSELECT 2")},
	}, "q"); err == nil || !strings.Contains(err.Error(), "a.sql:1") {
		t.Fatalf("a duplicate name says where: %v", err)
	}
}

type nqOrder struct {
	ID       int64
	Customer string
	Total    int
	Note     *string
	TenantID string
}

type nqListParams struct {
	Customer string
	IDs      []int64 `db:"ids"`
}

type nqNewOrder struct {
	Customer string
	Total    int
	Note     *string
}

var (
	nqGet      = One[int64, nqOrder]("NqGet")
	nqList     = Many[nqListParams, nqOrder]("NqList")
	nqCount    = One[NoParams, int]("NqCount")
	nqCreate   = Exec[nqNewOrder]("NqCreate")
	nqBump     = Exec[string]("NqBump")
	nqImport   = CopyFrom[nqNewOrder]("NqImport")
	nqCustomer = Many[string, string]("NqCustomers")
)

const nqSchema = `CREATE TABLE orders (id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL,
	customer TEXT NOT NULL, total INTEGER NOT NULL, note TEXT, UNIQUE (tenant_id, customer, total))`

const nqQueries = `
-- name: NqGet :one
SELECT id, customer, total, note, tenant_id FROM orders WHERE id = :id AND tenant_id = :tenant;

-- name: NqList :many
-- graft: readonly
SELECT id, customer, total, note, tenant_id FROM orders
WHERE tenant_id = :tenant AND (customer = :customer OR id IN (:ids)) ORDER BY id;

-- name: NqCount :one
-- graft: tenant=off
SELECT COUNT(*) FROM orders;

-- name: NqCreate :execlastid
INSERT INTO orders (tenant_id, customer, total, note) VALUES (:tenant, :customer, :total, :note);

-- name: NqBump :execrows
UPDATE orders SET total = total + 1 WHERE customer = :customer AND tenant_id = :tenant;

-- name: NqImport :copyfrom
INSERT INTO orders (tenant_id, customer, total, note) VALUES (:tenant, :customer, :total, :note)
ON CONFLICT DO NOTHING;

-- name: NqCustomers :many
SELECT DISTINCT customer FROM orders WHERE tenant_id = :tenant AND customer > :after ORDER BY customer;
`

func namedDB(t *testing.T, queries string) (*DB, error) {
	t.Helper()
	d := newDB(t, MigrationSet{})
	exec(t, d, nqSchema)
	if err := d.LoadQueries(fstest.MapFS{"q/orders.sql": {Data: []byte(queries)}}, "q"); err != nil {
		return d, err
	}
	return d, d.verifyQueries(context.Background())
}

func TestNamedQueries(t *testing.T) {
	d, err := namedDB(t, nqQueries)
	if err != nil {
		t.Fatal(err)
	}
	acme := graft.WithTenant(context.Background(), "acme")
	note := "gift"
	r, err := nqCreate.Run(acme, d, nqNewOrder{Customer: "ada", Total: 10, Note: &note})
	if err != nil || r.LastInsertID != 1 {
		t.Fatalf("execlastid: %+v %v", r, err)
	}
	_, _ = nqCreate.Run(acme, d, nqNewOrder{Customer: "bob", Total: 20}) // a nil pointer is NULL
	_, _ = nqCreate.Run(graft.WithTenant(context.Background(), "globex"), d, nqNewOrder{Customer: "ada", Total: 99})

	o, err := nqGet.Run(acme, d, 1)
	if err != nil || o.Customer != "ada" || *o.Note != "gift" || o.TenantID != "acme" {
		t.Fatalf("one with a scalar parameter: %+v %v", o, err)
	}
	if _, err := nqGet.Run(acme, d, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant's row is not found: %v", err)
	}
	if _, err := nqGet.Run(context.Background(), d, 1); !errors.Is(err, ErrNoTenant) {
		t.Fatalf(":tenant needs a tenant: %v", err)
	}

	got, err := nqList.Run(acme, d, nqListParams{Customer: "nobody", IDs: []int64{1, 2, 3}})
	if err != nil || len(got) != 2 || got[1].Note != nil {
		t.Fatalf("an IN list is expanded, and stays in the tenant: %+v %v", got, err)
	}
	if got, _ := nqList.Run(acme, d, nqListParams{Customer: "ada"}); len(got) != 1 {
		t.Fatalf("an empty IN list matches nothing: %+v", got)
	}
	if n, err := nqCount.Run(context.Background(), d, NoParams{}); err != nil || n != 3 {
		t.Fatalf("a scalar result and tenant=off: %d %v", n, err)
	}
	if r, err := nqBump.Run(acme, d, "ada"); err != nil || r.RowsAffected != 1 {
		t.Fatalf("execrows: %+v %v", r, err)
	}

	var seen []string
	err = nqCustomer.Each(acme, d, "", func(c string) error {
		seen = append(seen, c)
		return errors.New("enough")
	})
	if err == nil || err.Error() != "enough" || len(seen) != 1 {
		t.Fatalf("Each streams and stops on an error: %v %v", seen, err)
	}

	// Copy: many rows in chunks, ON CONFLICT kept once at the end.
	rows := make([]nqNewOrder, 2500)
	for i := range rows {
		rows[i] = nqNewOrder{Customer: "bulk", Total: i}
	}
	rows = append(rows, nqNewOrder{Customer: "ada", Total: 11}) // conflicts with ada's bumped order: skipped
	n, err := nqImport.Run(acme, d, rows)
	if err != nil || n != 2500 {
		t.Fatalf("copyfrom: %d %v", n, err)
	}

	// Everything joins the transaction in ctx.
	_ = d.Tx(acme, func(ctx context.Context) error {
		_, _ = nqCreate.Run(ctx, d, nqNewOrder{Customer: "carl", Total: 1})
		return errors.New("roll back")
	})
	if got, _ := nqList.Run(acme, d, nqListParams{Customer: "carl"}); len(got) != 0 {
		t.Fatal("a rolled-back transaction undoes a named statement")
	}
	// A batch is all or nothing.
	_, err = nqBump.Batch(acme, d, []string{"ada", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nqGet.Batch(acme, d, []int64{1, 99999}); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "item 1") {
		t.Fatalf("a batch names the failing item: %v", err)
	}
}

func TestNamedQueryObservability(t *testing.T) {
	rec := tracetest.Install(t)
	d, err := namedDB(t, nqQueries)
	if err != nil {
		t.Fatal(err)
	}
	acme := graft.WithTenant(context.Background(), "acme")
	_, _ = nqCreate.Run(acme, d, nqNewOrder{Customer: "ada", Total: 1})
	_, _ = nqGet.Run(acme, d, 404)
	if s, ok := rec.Find("NqCreate"); !ok || s.Attrs["db.query.summary"] != "NqCreate" || s.Attrs["db.operation.name"] != "INSERT" {
		t.Fatalf("a span named after the query: %+v %v", s, ok)
	}
	var hist, errs bool
	for _, m := range d.Metrics() {
		if m.Labels["query"] == "NqCreate" && m.Name == "db_query_duration_seconds" && m.Count == 1 {
			hist = true
		}
		if m.Labels["query"] == "NqGet" && m.Name == "db_query_errors_total" && m.Value == 0 {
			errs = true // not found is not a failure
		}
	}
	if !hist || !errs {
		t.Fatal("per-query metrics")
	}
	if qs := d.Queries(); len(qs) != 7 || qs[0].Name != "NqBump" {
		t.Fatalf("Queries lists them: %+v", qs)
	}
}

var (
	nqWrongKind = Many[NoParams, int]("NqWrongKind")
	nqNoField   = One[nqListParams, nqOrder]("NqNoField")
)

// Startup refuses what would fail later: bad SQL, a declaration that does not
// match its file, a readonly query that writes, a tenant table without :tenant.
func TestNamedQueriesAreCheckedAtStartup(t *testing.T) {
	_, err := namedDB(t, `
-- name: NqWrongKind :one
-- graft: tenant=off
SELECT COUNT(*) FROM orders;

-- name: NqNoField :one
SELECT id FROM orders WHERE id = :missing AND tenant_id = :tenant;

-- name: NqBadSQL :many
SELECT nope FROM orders WHERE tenant_id = :tenant;

-- name: NqLeaky :many
SELECT id FROM orders;

-- name: NqWrites :exec
-- graft: readonly
DELETE FROM orders WHERE tenant_id = :tenant;
`)
	if err == nil {
		t.Fatal("want a startup error")
	}
	for _, want := range []string{"5 named queries failed", "NqWrongKind (orders.sql:2) is :one but is declared as db.Many",
		"uses :missing", "NqBadSQL (orders.sql:9)", "NqLeaky (orders.sql:12) uses the tenant-scoped table orders but has 0 `tenant_id = :tenant` conditions",
		"NqWrites (orders.sql:15) is marked readonly but is a DELETE"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	_ = nqWrongKind
	_ = nqNoField
	if _, err := Many[NoParams, int]("NqUnknown").Run(context.Background(), newDB(t, MigrationSet{}), NoParams{}); !errors.Is(err, ErrUnknownQuery) {
		t.Fatalf("a query not loaded: %v", err)
	}
	d := newDB(t, MigrationSet{})
	if err := d.LoadQueries(fstest.MapFS{"q/a.sql": {Data: []byte("-- name: NqQ :one\nSELECT 1 WHERE 1 = ?")}}, "q"); err == nil || !strings.Contains(err.Error(), "literal ?") {
		t.Fatalf("a literal ? on SQLite: %v", err)
	}
}

func TestNamedQueryTimeout(t *testing.T) {
	d := newDB(t, MigrationSet{})
	if err := d.LoadQueries(fstest.MapFS{"q/a.sql": {Data: []byte(`-- name: NqSlow :one
-- graft: timeout=50ms
WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT MAX(x) FROM c`)}}, "q"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := One[NoParams, int64]("NqSlow").Run(context.Background(), d, NoParams{})
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("the timeout stops a runaway query: %v after %v", err, time.Since(start))
	}
}
