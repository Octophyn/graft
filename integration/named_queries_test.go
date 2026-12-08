package integration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

type itOrder struct {
	ID       int64
	Customer string
	Total    int
	Note     *string
}

type itFind struct {
	Customer string
	IDs      []int64 `db:"ids"`
	Min      int
}

type itNew struct {
	Customer string
	Total    int
	Note     *string
}

var (
	itList   = db.Many[itFind, itOrder]("ItList")
	itCreate = db.One[itNew, int64]("ItCreate") // RETURNING id on Postgres, LAST_INSERT_ID() elsewhere
	itImport = db.CopyFrom[itNew]("ItImport")
	itCount  = db.One[string, int]("ItCount")
	itBump   = db.Exec[string]("ItBump")
	itExcl   = db.Many[itFind, string]("ItExclude")
)

// Named queries on the real databases: placeholders ($n reused on Postgres,
// ? repeated on MySQL), IN lists, NULLs, copy in chunks, transactions, the
// tenant, and the startup check (prepare and tenant tables from the catalog).
func TestNamedQueriesOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		dsn = e.isolated(t, dsn)
		ctx := context.Background()
		d := e.open(t, dsn, db.MigrationSet{})
		if _, err := d.Exec(ctx, `CREATE TABLE orders (id `+e.serial+`, tenant_id VARCHAR(64) NOT NULL,
			customer VARCHAR(64) NOT NULL, total INT NOT NULL, note `+e.text+`)`); err != nil {
			t.Fatal(err)
		}
		create := `-- name: ItCreate :one
INSERT INTO orders (tenant_id, customer, total, note) VALUES (:tenant, :customer, :total, :note) RETURNING id;`
		if e.name == "mysql" {
			create = `-- name: ItCreate :one
SELECT 0 FROM orders WHERE tenant_id = :tenant AND customer = :customer AND total = :total AND note = :note LIMIT 0;`
		}
		queries := create + `

-- name: ItList :many
-- graft: readonly
SELECT id, customer, total, note FROM orders
WHERE tenant_id = :tenant AND (customer = :customer OR id IN (:ids)) AND total >= :min AND total >= :min
ORDER BY id;

-- name: ItImport :copyfrom
INSERT INTO orders (tenant_id, customer, total, note) VALUES (:tenant, :customer, :total, :note);

-- name: ItCount :one
SELECT COUNT(*) FROM orders WHERE tenant_id = :tenant AND customer = :customer;

-- name: ItBump :execrows
UPDATE orders SET total = total + 1 WHERE tenant_id = :tenant AND customer = :customer;

-- name: ItExclude :many
SELECT DISTINCT customer FROM orders WHERE tenant_id = :tenant AND id NOT IN (:ids) AND customer <> :customer ORDER BY customer;
`
		q := e.open(t, dsn, db.MigrationSet{})
		if err := q.LoadQueries(fstest.MapFS{"q/orders.sql": {Data: []byte(queries)}}, "q"); err != nil {
			t.Fatal(err)
		}
		if err := q.Start(ctx); err != nil {
			t.Fatalf("the startup check passes on %s: %v", e.name, err)
		}
		// graft db check on the real database: the columns of every query
		// described (LIMIT 0 inside a rolled-back transaction) and matched.
		findings, err := q.CheckQueries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range findings {
			if f.Severity == "error" && strings.HasPrefix(f.Query, "It") {
				t.Errorf("db check on %s: %+v", e.name, f)
			}
		}
		// graft db gen on the real catalog: Postgres types the parameters
		// itself (PREPARE), the columns come from the catalog.
		src, warns, err := q.GenerateQueryCode(ctx, "store")
		if err != nil {
			t.Fatalf("db gen on %s: %v", e.name, err)
		}
		code := string(src)
		for _, want := range []string{
			"type ItListRow struct",
			"Customer string",
			"Note     *string",
			"IDs      []int64 `db:\"ids\"`",
			"var ItList = db.Many[ItListParams, ItListRow](\"ItList\")",
			"var ItCount = db.One[string, int64](\"ItCount\")",
			"var ItBump = db.Exec[string](\"ItBump\")",
			"var ItImport = db.CopyFrom[ItImportParams](\"ItImport\")",
			"type ItImportParams struct {\n\tCustomer string\n\tTotal    int32\n\tNote     *string\n}",
		} {
			if !strings.Contains(code, want) {
				t.Errorf("db gen on %s: missing %q", e.name, want)
			}
		}
		if t.Failed() || len(warns) > 0 {
			t.Logf("%s\nwarnings: %v", code, warns)
		}
		acme := graft.WithTenant(ctx, "acme")
		note := "gift"
		rows := []itNew{{Customer: "ada", Total: 10, Note: &note}, {Customer: "bob", Total: 20}}
		for i := range 1500 {
			rows = append(rows, itNew{Customer: "bulk", Total: i})
		}
		if n, err := itImport.Run(acme, q, rows); err != nil || n != int64(len(rows)) {
			t.Fatalf("copy: %d %v", n, err)
		}
		if _, err := itImport.Run(graft.WithTenant(ctx, "globex"), q, []itNew{{Customer: "ada", Total: 99}}); err != nil {
			t.Fatal(err)
		}
		if e.name == "postgres" {
			id, err := itCreate.Run(acme, q, itNew{Customer: "carl", Total: 5})
			if err != nil || id == 0 {
				t.Fatalf("INSERT ... RETURNING with :one: %d %v", id, err)
			}
		}

		got, err := itList.Run(acme, q, itFind{Customer: "ada", IDs: []int64{2}, Min: 0})
		if err != nil || len(got) != 2 || got[0].Note == nil || *got[0].Note != "gift" || got[1].Note != nil {
			t.Fatalf("IN list, repeated parameter, NULL: %+v %v", got, err)
		}
		if got, _ := itList.Run(acme, q, itFind{Customer: "nobody", Min: 0}); len(got) != 0 {
			t.Fatalf("an empty IN list matches nothing: %+v", got)
		}
		// An empty NOT IN excludes nothing (NOT IN (NULL) IS NOT FALSE), on every engine.
		carl := map[bool]string{true: ",carl"}[e.name == "postgres"] // created above on Postgres only
		if got, err := itExcl.Run(acme, q, itFind{Customer: "bulk"}); err != nil || strings.Join(got, ",") != "ada,bob"+carl {
			t.Fatalf("NOT IN () on %s: %v %v", e.name, got, err)
		}
		if got, err := itExcl.Run(acme, q, itFind{Customer: "bulk", IDs: []int64{1}}); err != nil || strings.Join(got, ",") != "bob"+carl {
			t.Fatalf("NOT IN (1) on %s: %v %v", e.name, got, err)
		}
		if n, err := itCount.Run(acme, q, "ada"); err != nil || n != 1 {
			t.Fatalf("the tenant keeps globex's ada out: %d %v", n, err)
		}
		_ = q.Tx(acme, func(ctx context.Context) error {
			if _, err := itBump.Run(ctx, q, "bulk"); err != nil {
				t.Error(err)
			}
			return errors.New("roll back")
		})
		var sum int
		if err := q.QueryRow(ctx, "SELECT SUM(total) FROM orders WHERE customer = 'bulk'").Scan(&sum); err != nil || sum != 1499*1500/2 {
			t.Fatalf("the rolled-back bump left no trace: %d %v", sum, err)
		}

		// The startup check on the real catalog: a query on the tenant table
		// without :tenant, and a column that does not exist.
		bad := e.open(t, dsn, db.MigrationSet{})
		if err := bad.LoadQueries(fstest.MapFS{"q/bad.sql": {Data: []byte(`-- name: ItLeak :many
SELECT id FROM orders;

-- name: ItTypo :many
SELECT nope FROM orders WHERE tenant_id = :tenant;
`)}}, "q"); err != nil {
			t.Fatal(err)
		}
		err = bad.Start(ctx)
		if err == nil || !strings.Contains(err.Error(), "ItLeak (bad.sql:1) uses the tenant-scoped table orders") || !strings.Contains(err.Error(), "ItTypo (bad.sql:4)") {
			t.Fatalf("startup check on %s: %v", e.name, err)
		}
	})
}
