package db

import (
	"context"
	"strings"

	"github.com/Octophyn/graft/errs"
)

// ErrInvalidQuery is returned by FindBy, CountBy and ParseSort for a column
// the repository does not map, or one a sort parameter may not use (400). The
// column is in the error's details.
var ErrInvalidQuery = errs.BadRequest("INVALID_QUERY", "the query names a column that cannot be used")

// Cond is a condition on a column, for Repository.FindBy and CountBy. Build it
// with Eq, Ne, Lt, Le, Gt, Ge, In, Like, Contains, IsNull, NotNull, And and
// Or. Columns are checked against the repository's mapped columns and values
// are always bound as parameters, so neither can inject SQL.
type Cond struct {
	op   string // "=", "<>", "<", "<=", ">", ">=", "IN", "LIKE", "NULL", "NOT NULL", "AND", "OR"
	col  string
	vals []any
	sub  []Cond
}

// Eq is col = v; with a nil v it is col IS NULL.
func Eq(col string, v any) Cond {
	if v == nil {
		return IsNull(col)
	}
	return Cond{op: "=", col: col, vals: []any{v}}
}

// Ne is col <> v; with a nil v it is col IS NOT NULL. (As in SQL, a row whose
// col is NULL matches neither Eq nor Ne of a value.)
func Ne(col string, v any) Cond {
	if v == nil {
		return NotNull(col)
	}
	return Cond{op: "<>", col: col, vals: []any{v}}
}

// Lt is col < v.
func Lt(col string, v any) Cond { return Cond{op: "<", col: col, vals: []any{v}} }

// Le is col <= v.
func Le(col string, v any) Cond { return Cond{op: "<=", col: col, vals: []any{v}} }

// Gt is col > v.
func Gt(col string, v any) Cond { return Cond{op: ">", col: col, vals: []any{v}} }

// Ge is col >= v.
func Ge(col string, v any) Cond { return Cond{op: ">=", col: col, vals: []any{v}} }

// In is col IN (vals...). With no values it matches nothing.
func In(col string, vals ...any) Cond { return Cond{op: "IN", col: col, vals: vals} }

// Like is col LIKE pattern, with the pattern's % and _ as wildcards and ! as
// the escape character ("100!%" matches "100%"). For text typed by a user,
// use Contains, which escapes it. Case sensitivity is the
// database's: Postgres compares case-sensitively, MySQL by the column's
// collation, SQLite ignores ASCII case.
func Like(col, pattern string) Cond { return Cond{op: "LIKE", col: col, vals: []any{pattern}} }

// Contains is col LIKE '%s%' with s taken literally (its % and _ escaped).
func Contains(col, s string) Cond {
	return Cond{op: "LIKE", col: col, vals: []any{"%" + likeEscaper.Replace(s) + "%"}}
}

var likeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// IsNull is col IS NULL.
func IsNull(col string) Cond { return Cond{op: "NULL", col: col} }

// NotNull is col IS NOT NULL.
func NotNull(col string) Cond { return Cond{op: "NOT NULL", col: col} }

// And holds when every condition holds (an empty And always holds).
func And(conds ...Cond) Cond { return Cond{op: "AND", sub: conds} }

// Or holds when any condition holds (an empty Or never holds).
func Or(conds ...Cond) Cond { return Cond{op: "OR", sub: conds} }

// Order is one sort key: a column and a direction.
type Order struct {
	Column string
	Desc   bool
}

// Asc sorts by col, smallest first.
func Asc(col string) Order { return Order{Column: col} }

// Desc sorts by col, largest first.
func Desc(col string) Order { return Order{Column: col, Desc: true} }

// ParseSort reads a sort parameter such as "-created_at,name" (a leading "-"
// is descending) into orders, accepting only the allowed columns: a request
// must not sort by a column you did not choose to expose, since the order of
// rows reveals something about its values. An empty s gives no orders; any
// other column is ErrInvalidQuery.
//
//	sort, err := db.ParseSort(in.Sort.Value, "created_at", "name")
func ParseSort(s string, allowed ...string) ([]Order, error) {
	var out []Order
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		o := Order{Column: strings.TrimPrefix(strings.TrimPrefix(part, "-"), "+"), Desc: strings.HasPrefix(part, "-")}
		ok := false
		for _, a := range allowed {
			ok = ok || a == o.Column
		}
		if !ok {
			return nil, ErrInvalidQuery.WithMessage("cannot sort by this column").With("column", o.Column)
		}
		out = append(out, o)
	}
	return out, nil
}

// Query selects rows for Repository.FindBy.
type Query struct {
	Where []Cond  // all must hold
	Sort  []Order // then by ID, so pages are stable
	Page  Page
}

// FindBy returns a page of the rows matching q.Where, ordered by q.Sort and
// then by ID. A tenant-scoped repository adds the tenant as for Find.
//
//	orders, err := repo.FindBy(ctx, db.Query{
//	    Where: []db.Cond{db.Eq("status", "open"), db.Ge("total", 100)},
//	    Sort:  []db.Order{db.Desc("created_at")},
//	    Page:  db.Page{Limit: 20},
//	})
func (r *Repository[T, ID]) FindBy(ctx context.Context, q Query) ([]T, error) {
	tenant, err := r.tenant(ctx)
	if err != nil {
		return nil, err
	}
	where, args, err := r.whereSQL(q.Where)
	if err != nil {
		return nil, err
	}
	where, args = r.scoped(where, args, tenant)
	quote := r.d.dialect.Quote
	order := make([]string, 0, len(q.Sort)+1)
	byID := false
	for _, o := range q.Sort {
		col, err := r.column(o.Column)
		if err != nil {
			return nil, err
		}
		byID = byID || o.Column == r.idCol
		if o.Desc {
			order = append(order, quote(col)+" DESC")
		} else {
			order = append(order, quote(col)+" ASC")
		}
	}
	if !byID {
		order = append(order, quote(r.idCol)+" ASC")
	}
	limit, offset := q.Page.normalised()
	args = append(args, limit, offset)
	return QueryAll[T](ctx, r.d, "SELECT "+r.colSQL+" FROM "+quote(r.table)+" WHERE "+where+
		" ORDER BY "+strings.Join(order, ", ")+" LIMIT "+r.ph(len(args)-1)+" OFFSET "+r.ph(len(args)), args...)
}

// CountBy returns the number of rows matching every condition.
func (r *Repository[T, ID]) CountBy(ctx context.Context, where ...Cond) (int64, error) {
	tenant, err := r.tenant(ctx)
	if err != nil {
		return 0, err
	}
	w, args, err := r.whereSQL(where)
	if err != nil {
		return 0, err
	}
	w, args = r.scoped(w, args, tenant)
	var n int64
	err = r.d.QueryRow(ctx, "SELECT COUNT(*) FROM "+r.d.dialect.Quote(r.table)+" WHERE "+w, args...).Scan(&n)
	return n, err
}

// column returns the mapped column name, or ErrInvalidQuery.
func (r *Repository[T, ID]) column(name string) (string, error) {
	for _, c := range r.cols {
		if r.colName(c) == name {
			return name, nil
		}
	}
	return "", ErrInvalidQuery.With("column", name)
}

func (r *Repository[T, ID]) whereSQL(conds []Cond) (string, []any, error) {
	var args []any
	s, err := r.condSQL(And(conds...), &args)
	return s, args, err
}

func (r *Repository[T, ID]) condSQL(c Cond, args *[]any) (string, error) {
	switch c.op {
	case "AND", "OR":
		if len(c.sub) == 0 {
			if c.op == "AND" {
				return "1 = 1", nil
			}
			return "1 = 0", nil
		}
		parts := make([]string, len(c.sub))
		for i, s := range c.sub {
			p, err := r.condSQL(s, args)
			if err != nil {
				return "", err
			}
			parts[i] = "(" + p + ")"
		}
		return strings.Join(parts, " "+c.op+" "), nil
	case "":
		return "", ErrInvalidQuery.WithMessage("an empty condition (use the db.Eq, db.In... constructors)")
	}
	col, err := r.column(c.col)
	if err != nil {
		return "", err
	}
	q := r.d.dialect.Quote(col)
	bind := func(v any) string { *args = append(*args, v); return r.ph(len(*args)) }
	switch c.op {
	case "NULL":
		return q + " IS NULL", nil
	case "NOT NULL":
		return q + " IS NOT NULL", nil
	case "IN":
		if len(c.vals) == 0 {
			return "1 = 0", nil
		}
		phs := make([]string, len(c.vals))
		for i, v := range c.vals {
			phs[i] = bind(v)
		}
		return q + " IN (" + strings.Join(phs, ", ") + ")", nil
	case "LIKE":
		return q + " LIKE " + bind(c.vals[0]) + " ESCAPE '!'", nil
	default:
		return q + " " + c.op + " " + bind(c.vals[0]), nil
	}
}
