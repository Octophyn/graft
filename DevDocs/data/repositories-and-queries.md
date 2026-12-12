# Repositories and queries

Three ways to reach your data: a generic repository for CRUD with filtering and sorting, plain SQL helpers, and named queries in `.sql` files checked at startup and in CI.

## Repository: CRUD without SQL

```go
type Note struct {
	ID        int64     // the field named ID (or Id) is the key
	Title     string    // columns are snake_case field names
	Body      *string   // pointer = nullable column
	CreatedAt time.Time
}

notes, err := db.NewRepository[Note, int64](d, "notes")   // mapping mistakes fail startup

err = notes.Insert(ctx, &n)               // fills the generated ID
n, err := notes.FindByID(ctx, 7)          // db.IsNotFound(err)
rows, err := notes.Find(ctx, db.Page{Limit: 20, Offset: 40})
err = notes.Update(ctx, n)
err = notes.Save(ctx, &n)                 // insert or update
ok, err := notes.Exists(ctx, 7)
total, err := notes.Count(ctx)
err = notes.Delete(ctx, 7)                // ErrNotFound if absent
```

Options: `db.IDColumn("note_id")`, `db.ManualID()` (caller supplies the key),
`db.TenantColumn("tenant_id")` (see [tenancy](tenancy.md)).

### Filtering and sorting

```go
// GET /notes?status=open&q=report&sort=-created_at,title
sort, err := db.ParseSort(in.Sort.Value, "created_at", "title") // only these may be sorted by
if err != nil {
    return nil, err // 400 INVALID_QUERY
}
where := []db.Cond{db.Eq("status", in.Status.Value)}
if in.Q.Value != "" {
    where = append(where, db.Contains("title", in.Q.Value)) // % and _ taken literally
}
rows, err := notes.FindBy(ctx, db.Query{Where: where, Sort: sort, Page: db.Page{Limit: 20}})
total, err := notes.CountBy(ctx, where...)
```

- Conditions: `Eq`, `Ne` (with `nil`: `IS NULL` / `IS NOT NULL`), `Lt`, `Le`,
  `Gt`, `Ge`, `In` (empty: matches nothing), `Like` (`%`/`_` wildcards, `!`
  escapes), `Contains` (literal text), `IsNull`, `NotNull`, `And`, `Or`.
  `Where` is ANDed.
- **No SQL from input.** Column names must be columns the repository maps, or
  the call fails with `db.ErrInvalidQuery` (400) before any SQL is built;
  values are always bound parameters. There is no raw-SQL condition: write
  the query by hand (`QueryAll`) for anything these do not cover.
- `ParseSort(s, allowed...)` reads `-created_at,title`, accepting only the
  allowed columns. Do not expose every column: the order of rows says
  something about the values of the column sorted by.
- Rows are ordered by `Sort` and then by ID, so pages do not repeat or skip
  rows when sort keys tie.
- A tenant-scoped repository adds the tenant condition outside your
  conditions, so an `Or` cannot reach another tenant's rows.
- Case sensitivity of `Like`/`Contains` is the database's (Postgres:
  sensitive; MySQL: the column's collation; SQLite: ASCII case-insensitive).

## Custom SQL

For anything beyond CRUD, write the SQL; the helpers join the transaction in
`ctx`.

```go
rows, err := db.QueryAll[NoteStat](ctx, d, "SELECT title, COUNT(*) AS n FROM notes GROUP BY title")
one, err  := db.QueryOne[Note](ctx, d, "SELECT * FROM notes WHERE title = ?", title)
_, err    = d.Exec(ctx, "UPDATE notes SET title = ? WHERE id = ?", t, id)
```

`d.Pool()` returns the raw `*sql.DB` as an escape hatch.

## Named queries

SQL written in `.sql` files, each query under a name, used from Go through a
typed declaration. It does what sqlc does, inside the framework: the queries
are checked against the database when the application starts, traced,
counted, tenant-aware, and joined to the transaction in `ctx`.

```sql
-- queries/orders.sql

-- ListOrders lists a customer's orders.
-- name: ListOrders :many
-- graft: readonly, timeout=2s
SELECT id, customer, total, note FROM orders
WHERE tenant_id = :tenant AND (customer = :customer OR id IN (:ids))
ORDER BY id LIMIT :limit;

-- name: NewOrder :one
INSERT INTO orders (tenant_id, customer, total) VALUES (:tenant, :customer, :total) RETURNING id;

-- name: ImportOrders :copyfrom
INSERT INTO orders (tenant_id, customer, total) VALUES (:tenant, :customer, :total);
```

```go
//go:embed queries
var queryFiles embed.FS

var (
	ListOrders   = db.Many[ListOrdersParams, Order]("ListOrders")
	NewOrder     = db.One[NewOrderParams, int64]("NewOrder")
	ImportOrders = db.CopyFrom[NewOrderParams]("ImportOrders")
)

db.Module(db.WithQueries(queryFiles, "queries"))  // or db.DatasourceQueries for a named datasource

// type ListOrdersParams struct {
//     Customer string
//     IDs      []int64 `db:"ids"` // IDs alone would map to :i_ds; graft db gen writes the tag
//     Limit    int
// }
orders, err := ListOrders.Run(ctx, d, ListOrdersParams{Customer: "ada", IDs: ids, Limit: 50})
id, err     := NewOrder.Run(ctx, d, NewOrderParams{Customer: "ada", Total: 10})
n, err      := ImportOrders.Run(ctx, d, rows)
```

- **Kinds.** `:one` (`db.One`; `db.ErrNotFound` when there is no row),
  `:many` (`db.Many`; `Run` or `Each` to stream), `:exec`, `:execrows`,
  `:execresult`, `:execlastid` (`db.Exec`, returning `db.ExecResult`), and
  `:copyfrom` (`db.CopyFrom`: multi-row inserts in chunks within the
  database's parameter limit, in one transaction). `Batch` runs a declaration
  for many parameter values in one transaction. The `:batch*` kinds of sqlc are
  accepted as aliases.
- **Parameters** are `:name`, mapped to the fields of `P` by snake_case name or
  `db:"..."` tag; one parameter may be a plain value (`db.One[int64, Order]`);
  `db.NoParams` for none. A parameter may repeat. A slice inside `IN (:ids)`
  expands to one placeholder per element: an empty slice matches nothing, and
  under `NOT IN` excludes nothing; lists longer than one statement can carry
  (65535 values on Postgres and MySQL, 32766 on SQLite) are refused with 400
  `TOO_MANY_VALUES` before reaching the database. Every value is a bound
  argument, never SQL text. `nil` pointers are `NULL`. `::casts`, `:=`,
  strings, comments and dollar-quoted bodies are left alone, string literals
  read as the dialect reads them (backslash escapes on MySQL and in Postgres
  `E'...'` strings only); a positional `$1` is refused, so is a bare `?` on
  MySQL and SQLite (where it is the placeholder), and so is a `;` inside a
  query: one name is one statement.
- **Rows** are scanned into `R` like `QueryAll` (snake_case or `db:` tags; a
  pointer or `sql.Null*` for nullable columns), or into a single value when the
  query returns one column.
- **`:tenant`** is filled from the tenant in `ctx` (`graft.WithTenant`), never
  from `P`; with no tenant in `ctx` the query fails with `TENANT_REQUIRED`.
  At startup, every table or view with a `tenant_id` column (in any schema)
  that a query names needs its own `tenant_id = :tenant` condition (in
  `WHERE` or `ON`, or the `tenant_id` value of an `INSERT`); an assignment in
  `SET` does not count. A query that spans tenants on purpose says
  `-- graft: tenant=off`. The check reads the query's text: it catches a
  forgotten filter, not every way to weaken one (`... OR tenant_id = :tenant`
  passes), so review tenant-scoped queries as you would any access rule.
- **Annotations** (`-- graft:` after the name line): `readonly` (refused at
  startup if the query writes: `INSERT`/`UPDATE`/`DELETE`/`MERGE` anywhere,
  `SELECT ... INTO`, `FOR UPDATE`/`FOR SHARE`; a static check, not a read-only
  transaction), `timeout=2s`, `tenant=off`, and, for `graft db gen`,
  `notnull(a,b)`, `nullable(c)`, `types(p=int64)`.

### Checked at startup, and in CI

When the database starts (after migrations) every loaded query is prepared
against it, and the kinds are matched with the declarations, so a renamed
column, a typo or a `:many` declared as `db.One` fails the deploy rather than
the first request. Every problem is listed, with its file and line.

`graft db check` does that and more: it reads each query's result columns
(the read wrapped in `LIMIT 0`, inside a transaction that is rolled back,
read-only on Postgres and MySQL; statements are never run) and compares them with the row type, reports
declarations with no query and queries with no declaration, and warns on
`SELECT *` and `UPDATE`/`DELETE` without `WHERE`. `--json` for tooling.

### Generating the Go side (`graft db gen`)

```
graft db gen --out internal/store/queries_gen.go [--package store] [--check]
```

Writes the `<Name>Params` and `<Name>Row` types and the declarations, so the
SQL is the only thing written by hand. Result columns come from the database
and are traced to their table column: `NOT NULL` is a value, a nullable
column (or the outer side of a `LEFT JOIN`) a pointer; `COUNT` is an `int64`,
`SUM`/`MIN`/`MAX` take their column's type. Parameter types come from
Postgres itself; on MySQL and SQLite from the column a parameter is compared
with, inserted into or assigned to (`LIMIT`/`OFFSET` are `int`). Anything it
cannot infer becomes `any` with a warning: settle it with `types(...)`,
`notnull(...)` or `nullable(...)`. `numeric`/`decimal` map to `string` (no
float rounding). Run it against a development database with the migrations
applied; `--check` in CI fails when the file is stale. Then `graft generate`
adds the reflection-free codecs for the generated types.

### Observability

Each run is a span named after the query (`db.query.summary`,
`db.operation.name`), and `/_graft/metrics` has
`db_query_duration_seconds{query}` and `db_query_errors_total{query}`, so slow
or failing queries show up by name. `d.Queries()` lists what is loaded.
