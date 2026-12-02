package db

import (
	"context"
	stdsql "database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// Repository is a generic CRUD repository for a struct T keyed by ID.
//
// T maps to the table by convention: each exported field is a column named in
// snake_case. The ID field is the one named ID (or Id). Methods join the
// transaction carried by the context, so they compose with DB.Tx.
//
//	type User struct { ID int; Name string; Email string; CreatedAt time.Time }
//	users, err := db.NewRepository[User, int](d, "users")
//
// For anything beyond CRUD, write the SQL and use QueryAll / QueryOne with the
// same context; they share the transaction.
type Repository[T any, ID comparable] struct {
	d         *DB
	table     string
	cols      []column // all columns, in field order
	idCol     string
	idIdx     int
	auto      bool // database generates the ID
	colSQL    string
	tenantCol string // column holding the tenant; "" = not tenant-scoped
	tenantIdx int    // struct field of that column
}

// RepositoryOption customises NewRepository.
type RepositoryOption func(*repoConfig)

type repoConfig struct {
	idColumn  string
	manualID  bool
	tenantCol string
}

// TenantColumn makes the repository tenant-scoped (shared schema, one column
// says whose row it is). Every operation then applies the tenant in the context:
// reads and deletes only see that tenant's rows, Insert stamps the tenant on the
// new row, Update cannot move a row to another tenant. A context with no tenant
// is an error (ErrNoTenant), never "all tenants": scoping that can be skipped by
// forgetting something is not isolation. The struct needs a string field mapped
// to the column (TenantID maps to "tenant_id").
//
// Hand-written SQL gets none of this: use Tenant(ctx) to get the tenant and put
// it in your WHERE clause.
func TenantColumn(name string) RepositoryOption { return func(c *repoConfig) { c.tenantCol = name } }

// IDColumn overrides the primary-key column name (default: snake_case of the
// ID field, i.e. "id").
func IDColumn(name string) RepositoryOption { return func(c *repoConfig) { c.idColumn = name } }

// ManualID declares that callers assign IDs (no auto-increment): Insert
// always writes the ID field.
func ManualID() RepositoryOption { return func(c *repoConfig) { c.manualID = true } }

// NewRepository builds a repository for table. Mapping mistakes (no ID field,
// ID type mismatch) return an error, so they fail application startup.
func NewRepository[T any, ID comparable](d *DB, table string, opts ...RepositoryOption) (*Repository[T, ID], error) {
	var cfg repoConfig
	for _, o := range opts {
		o(&cfg)
	}
	t := reflect.TypeFor[T]()
	plan, err := planFor(t)
	if err != nil {
		return nil, err
	}
	r := &Repository[T, ID]{d: d, table: table, cols: plan.cols, idIdx: -1, auto: !cfg.manualID, tenantCol: cfg.tenantCol, tenantIdx: -1}
	for _, c := range plan.cols {
		if n := t.Field(c.field).Name; n == "ID" || n == "Id" {
			r.idIdx = c.field
			r.idCol = c.name
		}
	}
	if r.idIdx < 0 {
		return nil, fmt.Errorf("db: %s needs an ID field to be used with a Repository", t)
	}
	if cfg.idColumn != "" {
		r.idCol = cfg.idColumn
	}
	if idT := t.Field(r.idIdx).Type; idT != reflect.TypeFor[ID]() {
		return nil, fmt.Errorf("db: %s.ID is %s but the repository was declared with ID type %s", t, idT, reflect.TypeFor[ID]())
	}
	if r.tenantCol != "" {
		for _, c := range r.cols {
			if r.colName(c) == r.tenantCol {
				r.tenantIdx = c.field
			}
		}
		if r.tenantIdx < 0 {
			return nil, fmt.Errorf("db: %s has no field for the tenant column %q (a field named %s maps to it)", t, r.tenantCol, camel(r.tenantCol))
		}
		if r.tenantIdx == r.idIdx || t.Field(r.tenantIdx).Type.Kind() != reflect.String {
			return nil, fmt.Errorf("db: the tenant column %q of %s must be a string field other than the ID", r.tenantCol, t)
		}
	}
	q := d.dialect.Quote
	names := make([]string, len(r.cols))
	for i, c := range r.cols {
		names[i] = q(r.colName(c))
	}
	r.colSQL = strings.Join(names, ", ")
	return r, nil
}

func (r *Repository[T, ID]) colName(c column) string {
	if c.field == r.idIdx {
		return r.idCol
	}
	return c.name
}

func (r *Repository[T, ID]) ph(n int) string { return r.d.dialect.Placeholder(n) }

// tenant returns the tenant to scope by: "" for an unscoped repository, and
// ErrNoTenant when it is scoped and the context carries none.
func (r *Repository[T, ID]) tenant(ctx context.Context) (string, error) {
	if r.tenantCol == "" {
		return "", nil
	}
	return Tenant(ctx)
}

// scoped appends the tenant condition to a WHERE clause and its argument.
func (r *Repository[T, ID]) scoped(where string, args []any, tenant string) (string, []any) {
	if r.tenantCol == "" {
		return where, args
	}
	args = append(args, tenant)
	return where + " AND " + r.d.dialect.Quote(r.tenantCol) + " = " + r.ph(len(args)), args
}

// FindByID returns the row with the given ID, or ErrNotFound.
func (r *Repository[T, ID]) FindByID(ctx context.Context, id ID) (T, error) {
	tenant, err := r.tenant(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	where, args := r.scoped(r.d.dialect.Quote(r.idCol)+" = "+r.ph(1), []any{id}, tenant)
	return QueryOne[T](ctx, r.d, "SELECT "+r.colSQL+" FROM "+r.d.dialect.Quote(r.table)+" WHERE "+where, args...)
}

// Exists reports whether a row with the ID exists.
func (r *Repository[T, ID]) Exists(ctx context.Context, id ID) (bool, error) {
	tenant, err := r.tenant(ctx)
	if err != nil {
		return false, err
	}
	where, args := r.scoped(r.d.dialect.Quote(r.idCol)+" = "+r.ph(1), []any{id}, tenant)
	var one int
	err = r.d.QueryRow(ctx, "SELECT 1 FROM "+r.d.dialect.Quote(r.table)+" WHERE "+where, args...).Scan(&one)
	if err == stdsql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// Page selects a window of rows ordered by ID.
type Page struct {
	Limit  int // 0 means 50, capped at 1000
	Offset int
}

func (p Page) normalised() (limit, offset int) {
	limit = p.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 1000)
	return limit, max(p.Offset, 0)
}

// Find returns a page of rows ordered by ID.
func (r *Repository[T, ID]) Find(ctx context.Context, p Page) ([]T, error) {
	limit, offset := p.normalised()
	tenant, err := r.tenant(ctx)
	if err != nil {
		return nil, err
	}
	where, args := r.scoped("1 = 1", nil, tenant)
	args = append(args, limit, offset)
	return QueryAll[T](ctx, r.d, "SELECT "+r.colSQL+" FROM "+r.d.dialect.Quote(r.table)+" WHERE "+where+
		" ORDER BY "+r.d.dialect.Quote(r.idCol)+" LIMIT "+r.ph(len(args)-1)+" OFFSET "+r.ph(len(args)), args...)
}

// Count returns the number of rows.
func (r *Repository[T, ID]) Count(ctx context.Context) (int64, error) {
	tenant, err := r.tenant(ctx)
	if err != nil {
		return 0, err
	}
	where, args := r.scoped("1 = 1", nil, tenant)
	var n int64
	err = r.d.QueryRow(ctx, "SELECT COUNT(*) FROM "+r.d.dialect.Quote(r.table)+" WHERE "+where, args...).Scan(&n)
	return n, err
}

// Insert adds the row. With a database-generated ID (the default) a zero ID
// field is omitted and filled in from the database afterwards.
func (r *Repository[T, ID]) Insert(ctx context.Context, v *T) error {
	rv := reflect.ValueOf(v).Elem()
	tenant, err := r.tenant(ctx)
	if err != nil {
		return err
	}
	if r.tenantCol != "" { // the row belongs to the tenant of the request, whatever the struct says
		f := rv.Field(r.tenantIdx)
		if cur := f.String(); cur != "" && cur != tenant {
			return ErrTenantMismatch
		}
		f.SetString(tenant)
	}
	skipID := r.auto && rv.Field(r.idIdx).IsZero()
	var cols, phs []string
	var args []any
	for _, c := range r.cols {
		if skipID && c.field == r.idIdx {
			continue
		}
		cols = append(cols, r.d.dialect.Quote(r.colName(c)))
		args = append(args, rv.Field(c.field).Interface())
		phs = append(phs, r.ph(len(args)))
	}
	q := "INSERT INTO " + r.d.dialect.Quote(r.table) + " (" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(phs, ", ") + ")"
	if !skipID {
		_, err := r.d.Exec(ctx, q, args...)
		return err
	}
	idField := rv.Field(r.idIdx)
	if r.d.dialect.SupportsReturning() {
		return r.d.QueryRow(ctx, q+" RETURNING "+r.d.dialect.Quote(r.idCol), args...).Scan(idField.Addr().Interface())
	}
	res, err := r.d.Exec(ctx, q, args...)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	if !idField.CanInt() {
		return fmt.Errorf("db: cannot store generated id %d into %s", id, idField.Type())
	}
	idField.SetInt(id)
	return nil
}

// Update writes every column of the row identified by its ID. It returns
// ErrNotFound if no row has that ID.
func (r *Repository[T, ID]) Update(ctx context.Context, v T) error {
	rv := reflect.ValueOf(v)
	tenant, err := r.tenant(ctx)
	if err != nil {
		return err
	}
	if r.tenantCol != "" {
		if cur := rv.Field(r.tenantIdx).String(); cur != "" && cur != tenant {
			return ErrTenantMismatch // a row cannot be moved to (or edited as) another tenant
		}
	}
	var sets []string
	var args []any
	for _, c := range r.cols {
		if c.field == r.idIdx || (r.tenantCol != "" && c.field == r.tenantIdx) {
			continue
		}
		args = append(args, rv.Field(c.field).Interface())
		sets = append(sets, r.d.dialect.Quote(r.colName(c))+" = "+r.ph(len(args)))
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, rv.Field(r.idIdx).Interface())
	where, args := r.scoped(r.d.dialect.Quote(r.idCol)+" = "+r.ph(len(args)), args, tenant)
	res, err := r.d.Exec(ctx, "UPDATE "+r.d.dialect.Quote(r.table)+" SET "+strings.Join(sets, ", ")+" WHERE "+where, args...)
	if err := expectOne(res, err); !errors.Is(err, ErrNotFound) {
		return err
	}
	// MySQL counts the rows an UPDATE changed, not the rows it matched (unless
	// the DSN sets clientFoundRows=true), so writing the values a row already
	// has reports 0. Only a row that is really missing is ErrNotFound.
	found, err := r.Exists(ctx, rv.Field(r.idIdx).Interface().(ID))
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	return nil
}

// Save inserts when the ID field is zero, otherwise updates.
func (r *Repository[T, ID]) Save(ctx context.Context, v *T) error {
	if reflect.ValueOf(v).Elem().Field(r.idIdx).IsZero() {
		return r.Insert(ctx, v)
	}
	return r.Update(ctx, *v)
}

// Delete removes the row, returning ErrNotFound if it does not exist.
func (r *Repository[T, ID]) Delete(ctx context.Context, id ID) error {
	tenant, err := r.tenant(ctx)
	if err != nil {
		return err
	}
	where, args := r.scoped(r.d.dialect.Quote(r.idCol)+" = "+r.ph(1), []any{id}, tenant)
	res, err := r.d.Exec(ctx, "DELETE FROM "+r.d.dialect.Quote(r.table)+" WHERE "+where, args...)
	return expectOne(res, err)
}

func expectOne(res stdsql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// camel turns a snake_case column into the Go field name that maps to it
// ("tenant_id" is TenantID).
func camel(col string) string {
	var b strings.Builder
	for _, part := range strings.Split(col, "_") {
		switch {
		case part == "":
		case part == "id":
			b.WriteString("ID")
		default:
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}
