package db

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// Named queries are SQL kept in .sql files (see the query file format in
// sqlfile.go), loaded with WithQueries, and run through typed declarations:
//
//	//go:embed queries
//	var queryFiles embed.FS
//
//	var ListOrders = db.Many[ListOrdersParams, Order]("ListOrders")
//
//	graft.Run(db.Module(db.WithQueries(queryFiles, "queries")), ...)
//	orders, err := ListOrders.Run(ctx, d, ListOrdersParams{Customer: 7, Limit: 20})
//
// They join the transaction in ctx like every DB call, take the request's
// tenant as :tenant, are traced and measured under their name, and are
// checked against the database at startup (and by graft db check).

// NoParams is the parameter type of a query without parameters.
//
// Experimental: named queries may change in a minor release.
type NoParams struct{}

// ExecResult is what a statement did: RowsAffected for :execrows and
// :execresult, LastInsertID for :execlastid and :execresult (where the
// database reports it).
//
// Experimental: named queries may change in a minor release.
type ExecResult struct {
	RowsAffected int64
	LastInsertID int64
}

// ---- declarations

// queryDecl is a declaration, recorded so startup and graft db check can
// compare it with the query files.
type queryDecl struct {
	name   string
	kinds  []QueryKind
	params reflect.Type
	result reflect.Type // nil for statements
}

var (
	declMu sync.Mutex
	decls  []queryDecl
)

func declare(name string, params, result reflect.Type, kinds ...QueryKind) {
	if !validQueryName(name) {
		panic(fmt.Sprintf("db: query name %q must be a Go identifier", name))
	}
	declMu.Lock()
	decls = append(decls, queryDecl{name: name, kinds: kinds, params: params, result: result})
	declMu.Unlock()
}

func declarations() []queryDecl {
	declMu.Lock()
	defer declMu.Unlock()
	return append([]queryDecl(nil), decls...)
}

// OneQuery is a :one query: one row, or ErrNotFound.
//
// Experimental: named queries may change in a minor release.
type OneQuery[P, R any] struct{ name string }

// One declares a :one query by name. P is its parameter struct (NoParams, or
// the value itself for a query with one parameter); R is the row type.
//
// Experimental: named queries may change in a minor release.
func One[P, R any](name string) *OneQuery[P, R] {
	declare(name, reflect.TypeFor[P](), reflect.TypeFor[R](), KindOne)
	return &OneQuery[P, R]{name: name}
}

// Name returns the query's name.
func (q *OneQuery[P, R]) Name() string { return q.name }

// Run runs the query and returns its row, or ErrNotFound.
func (q *OneQuery[P, R]) Run(ctx context.Context, d *DB, p P) (R, error) {
	var zero R
	nq, err := d.named(q.name, KindOne)
	if err != nil {
		return zero, err
	}
	rows, done, err := nq.query(ctx, d, paramsOf(&p))
	if err != nil {
		return zero, err
	}
	var out R
	found := false
	err = scanEach(rows, func(v R) error { out, found = v, true; return errStopScan })
	if errors.Is(err, errStopScan) {
		err = nil
	}
	if err == nil && !found {
		err = ErrNotFound
	}
	done(err)
	return out, err
}

// Batch runs the query once for each parameter set, in one transaction (the
// one in ctx, or a new one), and returns the rows in order.
func (q *OneQuery[P, R]) Batch(ctx context.Context, d *DB, ps []P) ([]R, error) {
	return batch(ctx, d, ps, func(ctx context.Context, p P) (R, error) { return q.Run(ctx, d, p) })
}

// ManyQuery is a :many query: every row.
//
// Experimental: named queries may change in a minor release.
type ManyQuery[P, R any] struct{ name string }

// Many declares a :many query by name.
//
// Experimental: named queries may change in a minor release.
func Many[P, R any](name string) *ManyQuery[P, R] {
	declare(name, reflect.TypeFor[P](), reflect.TypeFor[R](), KindMany)
	return &ManyQuery[P, R]{name: name}
}

// Name returns the query's name.
func (q *ManyQuery[P, R]) Name() string { return q.name }

// Run runs the query and returns every row (nil when there are none).
func (q *ManyQuery[P, R]) Run(ctx context.Context, d *DB, p P) ([]R, error) {
	var out []R
	err := q.Each(ctx, d, p, func(v R) error { out = append(out, v); return nil })
	return out, err
}

// Each runs the query and calls fn for each row as it is read, without
// holding them all in memory; an error from fn stops it and is returned.
func (q *ManyQuery[P, R]) Each(ctx context.Context, d *DB, p P, fn func(R) error) error {
	nq, err := d.named(q.name, KindMany)
	if err != nil {
		return err
	}
	rows, done, err := nq.query(ctx, d, paramsOf(&p))
	if err != nil {
		return err
	}
	err = scanEach(rows, fn)
	done(err)
	return err
}

// Batch runs the query once for each parameter set, in one transaction.
func (q *ManyQuery[P, R]) Batch(ctx context.Context, d *DB, ps []P) ([][]R, error) {
	return batch(ctx, d, ps, func(ctx context.Context, p P) ([]R, error) { return q.Run(ctx, d, p) })
}

// ExecQuery is a statement (:exec, :execrows, :execresult or :execlastid).
//
// Experimental: named queries may change in a minor release.
type ExecQuery[P any] struct{ name string }

// Exec declares a statement by name.
//
// Experimental: named queries may change in a minor release.
func Exec[P any](name string) *ExecQuery[P] {
	declare(name, reflect.TypeFor[P](), nil, KindExec, KindExecRows, KindExecResult, KindExecLastID)
	return &ExecQuery[P]{name: name}
}

// Name returns the statement's name.
func (q *ExecQuery[P]) Name() string { return q.name }

// Run runs the statement. The result carries what the query's kind asks for.
func (q *ExecQuery[P]) Run(ctx context.Context, d *DB, p P) (ExecResult, error) {
	nq, err := d.named(q.name, KindExec)
	if err != nil {
		return ExecResult{}, err
	}
	return nq.exec(ctx, d, paramsOf(&p))
}

// Batch runs the statement once for each parameter set, in one transaction,
// and returns the totals (RowsAffected summed, the last LastInsertID).
func (q *ExecQuery[P]) Batch(ctx context.Context, d *DB, ps []P) (ExecResult, error) {
	rs, err := batch(ctx, d, ps, func(ctx context.Context, p P) (ExecResult, error) { return q.Run(ctx, d, p) })
	var total ExecResult
	for _, r := range rs {
		total.RowsAffected += r.RowsAffected
		if r.LastInsertID != 0 {
			total.LastInsertID = r.LastInsertID
		}
	}
	return total, err
}

// CopyQuery is a :copyfrom query: a single-row INSERT run for many rows.
//
// Experimental: named queries may change in a minor release.
type CopyQuery[R any] struct{ name string }

// CopyFrom declares a :copyfrom query by name; R holds one row's parameters.
//
// Experimental: named queries may change in a minor release.
func CopyFrom[R any](name string) *CopyQuery[R] {
	declare(name, reflect.TypeFor[R](), nil, KindCopyFrom)
	return &CopyQuery[R]{name: name}
}

// Name returns the query's name.
func (q *CopyQuery[R]) Name() string { return q.name }

// Run inserts every row, as multi-row INSERTs as large as the database
// allows, in one transaction (the one in ctx, or a new one): all rows or
// none. It returns the number of rows inserted.
func (q *CopyQuery[R]) Run(ctx context.Context, d *DB, rows []R) (int64, error) {
	nq, err := d.named(q.name, KindCopyFrom)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	var total int64
	err = d.inTx(ctx, func(ctx context.Context) error {
		n, err := nq.copyFrom(ctx, d, reflect.TypeFor[R](), len(rows), func(i int) paramSrc { return paramsOf(&rows[i]) })
		total = n
		return err
	})
	return total, err
}

// batch runs fn for each parameter set inside one transaction.
func batch[P, T any](ctx context.Context, d *DB, ps []P, fn func(context.Context, P) (T, error)) ([]T, error) {
	out := make([]T, 0, len(ps))
	err := d.inTx(ctx, func(ctx context.Context) error {
		for i, p := range ps {
			v, err := fn(ctx, p)
			if err != nil {
				return fmt.Errorf("item %d: %w", i, err)
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// inTx runs fn in the transaction of ctx, or in a new one.
func (d *DB) inTx(ctx context.Context, fn func(context.Context) error) error {
	if st := txFrom(ctx); st != nil && st.db == d {
		return fn(ctx)
	}
	return d.Tx(ctx, fn)
}

// ---- loading

// WithQueries loads the named queries in the .sql files under dir of fsys
// into the default database (see One, Many, Exec, CopyFrom). They are checked
// against the database when it starts.
//
// Experimental: named queries may change in a minor release.
func WithQueries(fsys fs.FS, dir string) ModuleOption {
	return func(o *moduleOpts) { o.queries = append(o.queries, querySource{fsys, dir}) }
}

// DatasourceQueries loads named queries into one extra datasource.
//
// Experimental: named queries may change in a minor release.
func DatasourceQueries(fsys fs.FS, dir string) DatasourceOption {
	return func(s *datasourceSpec) { s.queries = append(s.queries, querySource{fsys, dir}) }
}

type querySource struct {
	fsys fs.FS
	dir  string
}

// LoadQueries loads named queries into d, for a database made with New. A
// query already loaded is an error. Call it before Start, which checks them.
//
// Experimental: named queries may change in a minor release.
func (d *DB) LoadQueries(fsys fs.FS, dir string) error {
	qs, err := loadQueryFilesFor(fsys, dir, d.dialect.Name() == "mysql") // MySQL strings take backslash escapes
	if err != nil {
		return err
	}
	d.namedMu.Lock()
	defer d.namedMu.Unlock()
	if d.namedQs == nil {
		d.namedQs = map[string]*namedQuery{}
	}
	qmark := d.dialect.Placeholder(1) == d.dialect.Placeholder(2)
	for _, q := range qs {
		if _, dup := d.namedQs[q.Name]; dup {
			return fmt.Errorf("db: query %s is loaded twice", q.Name)
		}
		if qmark && q.question {
			return fmt.Errorf("db: %s:%d: query %s has a literal ?, which %s takes for a parameter: use :name", q.File, q.Line, q.Name, d.dialect.Name())
		}
		if q.Kind == KindExecLastID && d.dialect.Name() == "postgres" {
			return fmt.Errorf("db: %s:%d: query %s: Postgres reports no last insert id; use INSERT ... RETURNING id with :one", q.File, q.Line, q.Name)
		}
		nq := &namedQuery{parsedQuery: q, qmark: qmark, dialect: d.dialect.Name(), ph: d.dialect.Placeholder}
		if q.Kind == KindCopyFrom {
			if err := nq.splitValues(); err != nil {
				return fmt.Errorf("db: %s:%d: query %s: %w", q.File, q.Line, q.Name, err)
			}
		}
		d.namedQs[q.Name] = nq
		loadedMu.Lock()
		loadedAnywhere[q.Name] = true
		loadedMu.Unlock()
	}
	return nil
}

// loadedAnywhere is every query name loaded into any database of the
// process, so a declaration of another datasource's query is not "missing".
var (
	loadedMu       sync.Mutex
	loadedAnywhere = map[string]bool{}
)

// Queries describes the named queries loaded into d, sorted by name.
//
// Experimental: named queries may change in a minor release.
func (d *DB) Queries() []QueryInfo {
	d.namedMu.RLock()
	defer d.namedMu.RUnlock()
	out := make([]QueryInfo, 0, len(d.namedQs))
	for _, q := range d.namedQs {
		out = append(out, q.QueryInfo)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ErrUnknownQuery is returned when a declared query is not loaded into the
// database it is run on.
//
// Experimental: named queries may change in a minor release.
var ErrUnknownQuery = errors.New("db: unknown named query")

func (d *DB) named(name string, want QueryKind) (*namedQuery, error) {
	d.namedMu.RLock()
	q, ok := d.namedQs[name]
	d.namedMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w %s (is its file loaded with db.WithQueries on this database?)", ErrUnknownQuery, name)
	}
	if !kindFits(want, q.Kind) {
		return nil, fmt.Errorf("db: query %s is :%s in %s:%d, but declared as %s", name, q.Kind, q.File, q.Line, declaredAs(want))
	}
	return q, nil
}

func kindFits(want, have QueryKind) bool {
	if want == KindExec {
		return have == KindExec || have == KindExecRows || have == KindExecResult || have == KindExecLastID
	}
	return want == have
}

func declaredAs(k QueryKind) string {
	switch k {
	case KindOne:
		return "db.One"
	case KindMany:
		return "db.Many"
	case KindCopyFrom:
		return "db.CopyFrom"
	}
	return "db.Exec"
}

// ---- running

type namedQuery struct {
	*parsedQuery
	qmark   bool // the dialect's placeholder is ? (every use is its own argument)
	dialect string
	ph      func(int) string // the dialect's placeholder for the n-th argument
	binders sync.Map         // reflect.Type -> *binder
	stats   queryStats

	// :copyfrom: the SQL before, inside and after the VALUES tuple.
	copyHead, copyTail []sqlPart
	copyRow            []sqlPart
}

// binder maps a parameter type onto a query's parameters.
type binder struct {
	scalar  bool
	fields  map[string][]int // parameter -> field index path
	inList  map[int]bool     // part index -> a slice parameter expanded inside IN (...)
	static  string           // the SQL, when nothing is expanded
	order   []string         // parameter of each placeholder in static
	dynamic bool
}

var (
	valuerType  = reflect.TypeFor[driver.Valuer]()
	timeType    = reflect.TypeFor[time.Time]()
	scannerType = reflect.TypeFor[stdsql.Scanner]()
)

func (q *namedQuery) binderFor(t reflect.Type) (*binder, error) {
	if b, ok := q.binders.Load(t); ok {
		return b.(*binder), nil
	}
	b, err := q.newBinder(t, q.parts)
	if err != nil {
		return nil, err
	}
	q.binders.Store(t, b)
	return b, nil
}

func (q *namedQuery) newBinder(t reflect.Type, parts []sqlPart) (*binder, error) {
	b := &binder{fields: map[string][]int{}, inList: map[int]bool{}}
	var names []string
	for _, p := range q.Params {
		if p.Name != TenantParam {
			names = append(names, p.Name)
		}
	}
	switch {
	case t == reflect.TypeFor[NoParams]():
		if len(names) > 0 {
			return nil, fmt.Errorf("db: query %s takes %s, but is declared with NoParams", q.Name, paramList(names))
		}
	case t.Kind() == reflect.Struct && t != timeType && !reflect.PointerTo(t).Implements(valuerType) && !t.Implements(valuerType):
		plan, err := planFor(t)
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			i, ok := plan.byName[n]
			if !ok {
				return nil, fmt.Errorf("db: query %s (%s:%d) uses :%s, which %s has no field for (fields map to snake_case names or db:\"...\" tags)", q.Name, q.File, q.Line, n, t)
			}
			b.fields[n] = []int{i}
		}
	default:
		if len(names) != 1 {
			return nil, fmt.Errorf("db: query %s takes %s: give a struct, not a %s", q.Name, paramList(names), t)
		}
		b.scalar = true
		b.fields[names[0]] = nil
	}
	for i, part := range parts {
		if part.param == "" || part.param == TenantParam {
			continue
		}
		ft := t
		if !b.scalar {
			ft = t.FieldByIndex(b.fields[part.param]).Type
		}
		if isListType(ft) && insideIn(parts, i) {
			b.inList[i] = true
			b.dynamic = true
		}
	}
	if !b.dynamic {
		b.static, b.order = q.render(parts, nil, nil)
	}
	return b, nil
}

func paramList(names []string) string {
	if len(names) == 0 {
		return "no parameters"
	}
	return ":" + strings.Join(names, ", :")
}

// isListType reports a slice that is a list of values: not []byte, and not a
// type that is a database value itself (an array type of a driver).
func isListType(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 && !t.Implements(valuerType)
}

// insideIn reports a parameter that is the whole of an IN (...) list.
func insideIn(parts []sqlPart, i int) bool {
	if i == 0 || i+1 >= len(parts) {
		return false
	}
	before := strings.TrimRight(parts[i-1].text, " \t\r\n")
	after := strings.TrimLeft(parts[i+1].text, " \t\r\n")
	if !strings.HasSuffix(before, "(") || !strings.HasPrefix(after, ")") {
		return false
	}
	before = strings.TrimRight(strings.TrimSuffix(before, "("), " \t\r\n")
	if len(before) < 2 || !strings.EqualFold(before[len(before)-2:], "in") {
		return false
	}
	return len(before) == 2 || !isIdentPart(before[len(before)-3])
}

// notIn reports an IN list preceded by NOT (x NOT IN (:ids)).
func notIn(parts []sqlPart, i int) bool {
	before := strings.TrimRight(parts[i-1].text, " \t\r\n")
	before = strings.TrimRight(strings.TrimSuffix(before, "("), " \t\r\n")
	before = strings.TrimRight(before[:len(before)-2], " \t\r\n") // "in"
	return len(before) >= 3 && strings.EqualFold(before[len(before)-3:], "not") &&
		(len(before) == 3 || !isIdentPart(before[len(before)-4]))
}

// render writes the SQL with the dialect's placeholders. lens gives the
// length of each expanded IN list (by part index); it returns the parameter
// behind each placeholder ("name#k" for the k-th element of a list).
func (q *namedQuery) render(parts []sqlPart, inList map[int]bool, lens map[int]int) (string, []string) {
	var sb strings.Builder
	var order []string
	index := map[string]int{} // $n dialects: a parameter used twice is one argument
	ph := func(key string) {
		if !q.qmark {
			if n, ok := index[key]; ok {
				sb.WriteString(q.ph(n))
				return
			}
			order = append(order, key)
			index[key] = len(order)
			sb.WriteString(q.ph(len(order)))
			return
		}
		order = append(order, key)
		sb.WriteString("?")
	}
	closeNotIn := false
	for i, p := range parts {
		if p.param == "" {
			if closeNotIn {
				// x NOT IN (NULL) is NULL for every x: "IS NOT FALSE" makes the
				// empty NOT IN true, as an empty set excludes nothing. IN binds
				// tighter than IS in Postgres, MySQL and SQLite.
				closeNotIn = false
				if k := strings.IndexByte(p.text, ')'); k >= 0 {
					sb.WriteString(p.text[:k+1])
					sb.WriteString(" IS NOT FALSE")
					sb.WriteString(p.text[k+1:])
					continue
				}
			}
			sb.WriteString(p.text)
			continue
		}
		if inList[i] {
			n := lens[i]
			if n == 0 {
				sb.WriteString("NULL") // IN (NULL) matches nothing
				closeNotIn = notIn(parts, i)
				continue
			}
			for k := range n {
				if k > 0 {
					sb.WriteString(", ")
				}
				ph(fmt.Sprintf("%s#%d", p.param, k))
			}
			continue
		}
		ph(p.param)
	}
	return sb.String(), order
}

// paramSrc reads the parameters of one call: through generated code when
// there is some (RowCodec), else by reflection.
type paramSrc struct {
	t     reflect.Type
	value func(b *binder, name string) any
	list  func(b *binder, name string) []any
}

func paramsOf[P any](p *P) paramSrc {
	t := reflect.TypeFor[P]()
	if c := rowCodec[P](); c != nil {
		return paramSrc{t: t,
			value: func(_ *binder, n string) any { v, _ := c.Value(p, n); return v },
			list:  func(_ *binder, n string) []any { l, _ := c.List(p, n); return l },
		}
	}
	v := reflect.ValueOf(p).Elem()
	field := func(b *binder, n string) reflect.Value {
		if b.scalar {
			return v
		}
		return v.FieldByIndex(b.fields[n])
	}
	return paramSrc{t: t,
		value: func(b *binder, n string) any { return argOf(field(b, n)) },
		list: func(b *binder, n string) []any {
			fv := field(b, n)
			out := make([]any, fv.Len())
			for i := range out {
				out[i] = argOf(fv.Index(i))
			}
			return out
		},
	}
}

// bind returns the SQL and arguments of one call.
func (q *namedQuery) bind(ctx context.Context, src paramSrc, parts []sqlPart, b *binder) (string, []any, error) {
	var tenant string
	if q.UsesTenant() {
		t, err := Tenant(ctx)
		if err != nil {
			return "", nil, err
		}
		tenant = t
	}
	sql, order := b.static, b.order
	var lists map[string][]any
	if b.dynamic {
		lists = map[string][]any{}
		lens := map[int]int{}
		total := len(b.order) // the placeholders that are not list elements, at most
		for i := range b.inList {
			name := parts[i].param
			if _, ok := lists[name]; !ok {
				lists[name] = src.list(b, name)
			}
			lens[i] = len(lists[name])
			total += lens[i]
		}
		if limit := maxParams(q.dialect); total > limit {
			return "", nil, errs.BadRequest("TOO_MANY_VALUES",
				fmt.Sprintf("query %s: its lists have %d values in all, more than the %d one statement can carry", q.Name, total, limit))
		}
		sql, order = q.render(parts, b.inList, lens)
	}
	args := make([]any, len(order))
	for i, key := range order {
		name, elem, isElem := strings.Cut(key, "#")
		switch {
		case name == TenantParam:
			args[i] = tenant
		case isElem:
			k := 0
			fmt.Sscan(elem, &k)
			args[i] = lists[name][k]
		default:
			args[i] = src.value(b, name)
		}
	}
	return sql, args, nil
}

// argOf is a field's value as a query argument: nil for a nil pointer (NULL).
func argOf(v reflect.Value) any {
	if (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
		return nil
	}
	return v.Interface()
}

// call prepares one call: bound SQL, the context with the query's timeout and
// span, and the function that ends them.
func (q *namedQuery) call(ctx context.Context, d *DB, src paramSrc, parts []sqlPart) (context.Context, string, []any, func(error), error) {
	b, err := q.binderFor(src.t)
	if err != nil {
		return ctx, "", nil, nil, err
	}
	sql, args, err := q.bind(ctx, src, parts, b)
	if err != nil {
		return ctx, "", nil, nil, err
	}
	if err := d.admit(ctx); err != nil {
		return ctx, "", nil, nil, err
	}
	cancel := func() {}
	if q.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, q.Timeout)
	}
	start := time.Now()
	ctx, span := d.namedSpan(ctx, q.Name, sql)
	done := func(err error) {
		if errors.Is(err, ErrNotFound) {
			err = nil // not a failure of the query
		}
		span.End(err)
		q.stats.observe(time.Since(start), err)
		cancel()
	}
	return ctx, sql, args, done, nil
}

func (q *namedQuery) query(ctx context.Context, d *DB, src paramSrc) (*stdsql.Rows, func(error), error) {
	ctx, sql, args, done, err := q.call(ctx, d, src, q.parts)
	if err != nil {
		return nil, nil, err
	}
	rows, err := d.conn(ctx).QueryContext(ctx, sql, args...)
	if err != nil {
		done(err)
		return nil, nil, fmt.Errorf("db: query %s: %w", q.Name, err)
	}
	return rows, done, nil
}

func (q *namedQuery) exec(ctx context.Context, d *DB, src paramSrc) (ExecResult, error) {
	ctx, sql, args, done, err := q.call(ctx, d, src, q.parts)
	if err != nil {
		return ExecResult{}, err
	}
	res, err := d.conn(ctx).ExecContext(ctx, sql, args...)
	if err != nil {
		done(err)
		return ExecResult{}, fmt.Errorf("db: query %s: %w", q.Name, err)
	}
	var out ExecResult
	switch q.Kind {
	case KindExecRows, KindExecResult:
		out.RowsAffected, err = res.RowsAffected()
		if err == nil && q.Kind == KindExecResult {
			out.LastInsertID, _ = res.LastInsertId() // not every database reports it
		}
	case KindExecLastID:
		out.LastInsertID, err = res.LastInsertId()
	}
	done(err)
	return out, err
}

// ---- :copyfrom

// splitValues finds the VALUES (...) tuple of a :copyfrom INSERT, which is
// repeated for each row.
func (q *namedQuery) splitValues() error {
	head := ""
	for _, p := range q.parts {
		if p.param == "" {
			head += p.text
		} else {
			head += "\x00"
		}
	}
	up := strings.ToUpper(head)
	if !strings.HasPrefix(strings.TrimSpace(up), "INSERT") {
		return errors.New(":copyfrom needs an INSERT")
	}
	at := strings.LastIndex(up, "VALUES")
	if at < 0 {
		return errors.New(":copyfrom needs INSERT ... VALUES (...) with one row of parameters")
	}
	open := strings.Index(head[at:], "(")
	if open < 0 {
		return errors.New(":copyfrom needs a parenthesised VALUES row")
	}
	open += at
	depth, close := 0, -1
	for i := open; i < len(head); i++ {
		switch head[i] {
		case '\'', '"', '`': // a literal or quoted name: its parentheses do not count
			quote := head[i]
			for i++; i < len(head) && head[i] != quote; i++ {
				if head[i] == '\\' && quote == '\'' && q.backslash { // MySQL's escapes
					i++
				}
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				close = i
			}
		}
		if close >= 0 {
			break
		}
	}
	if close < 0 {
		return errors.New(":copyfrom: the VALUES row is not closed")
	}
	// Split the parts at the byte offsets open..close (inclusive).
	pos := 0
	for _, p := range q.parts {
		width := len(p.text)
		if p.param != "" {
			width = 1
		}
		segStart, segEnd := pos, pos+width
		pos = segEnd
		switch {
		case p.param != "":
			switch {
			case segStart > open && segEnd <= close+1:
				q.copyRow = append(q.copyRow, p)
			default:
				return fmt.Errorf(":copyfrom: parameter :%s must be inside the VALUES row", p.param)
			}
		default:
			cut := func(a, b int) string { return p.text[max(a-segStart, 0):min(b-segStart, width)] }
			if segStart < open {
				q.copyHead = append(q.copyHead, sqlPart{text: cut(segStart, min(segEnd, open))})
			}
			if segEnd > open && segStart <= close {
				q.copyRow = append(q.copyRow, sqlPart{text: cut(max(segStart, open), min(segEnd, close+1))})
			}
			if segEnd > close+1 {
				q.copyTail = append(q.copyTail, sqlPart{text: cut(max(segStart, close+1), segEnd)})
			}
		}
	}
	return nil
}

// maxParams is how many parameters one statement may carry.
func maxParams(dialect string) int {
	switch dialect {
	case "postgres", "mysql":
		return 65535
	case "sqlite":
		return 32766
	}
	return 999
}

func (q *namedQuery) copyFrom(ctx context.Context, d *DB, t reflect.Type, count int, row func(int) paramSrc) (int64, error) {
	perRow := 0
	for _, p := range q.copyRow {
		if p.param != "" {
			perRow++
		}
	}
	chunk := 1000
	if perRow > 0 {
		chunk = min(chunk, max(1, maxParams(q.dialect)/perRow))
	}
	b, err := q.binderFor(t)
	if err != nil {
		return 0, err
	}
	var total int64
	for start := 0; start < count; start += chunk {
		end := min(start+chunk, count)
		var parts []sqlPart
		parts = append(parts, q.copyHead...)
		for i := start; i < end; i++ {
			if i > start {
				parts = append(parts, sqlPart{text: ", "})
			}
			for _, p := range q.copyRow {
				if p.param != "" {
					parts = append(parts, sqlPart{param: fmt.Sprintf("%s@%d", p.param, i)})
				} else {
					parts = append(parts, p)
				}
			}
		}
		parts = append(parts, q.copyTail...)
		sql, order := q.render(parts, nil, nil)
		var tenant string
		if q.UsesTenant() {
			if tenant, err = Tenant(ctx); err != nil {
				return total, err
			}
		}
		args := make([]any, len(order))
		for k, key := range order {
			name, idx, _ := strings.Cut(key, "@")
			if name == TenantParam {
				args[k] = tenant
				continue
			}
			i := 0
			fmt.Sscan(idx, &i)
			args[k] = row(i).value(b, name)
		}
		if err := d.admit(ctx); err != nil {
			return total, err
		}
		cctx, span := d.namedSpan(ctx, q.Name, sql)
		began := time.Now()
		res, err := d.conn(cctx).ExecContext(cctx, sql, args...)
		span.End(err)
		q.stats.observe(time.Since(began), err)
		if err != nil {
			return total, fmt.Errorf("db: query %s (rows %d to %d): %w", q.Name, start, end-1, err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}

// ---- scanning

var errStopScan = errors.New("stop")

// scanEach reads rows into R (a struct mapped by column name, or a single
// column into a plain value) and calls fn for each; it closes rows.
func scanEach[R any](rows *stdsql.Rows, fn func(R) error) error {
	defer rows.Close()
	t := reflect.TypeFor[R]()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	scalar := t.Kind() != reflect.Struct || t == timeType || reflect.PointerTo(t).Implements(scannerType)
	if c := rowCodec[R](); c != nil && !scalar {
		var probe R
		for _, n := range cols {
			if c.Field(&probe, strings.ToLower(n)) == nil {
				return fmt.Errorf("db: column %q has no field in %s (fields map to snake_case names or db:\"...\" tags)", n, t)
			}
		}
		for rows.Next() {
			var v R
			dest := make([]any, len(cols))
			for i, n := range cols {
				dest[i] = c.Field(&v, strings.ToLower(n))
			}
			if err := rows.Scan(dest...); err != nil {
				return fmt.Errorf("db: scan into %s: %w", t, err)
			}
			if err := fn(v); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	var idx [][]int
	if scalar {
		if len(cols) != 1 {
			return fmt.Errorf("db: %d columns cannot be read into a %s: use a struct", len(cols), t)
		}
	} else {
		plan, err := planFor(t)
		if err != nil {
			return err
		}
		idx = make([][]int, len(cols))
		for i, n := range cols {
			f, ok := plan.byName[strings.ToLower(n)]
			if !ok {
				return fmt.Errorf("db: column %q has no field in %s (fields map to snake_case names or db:\"...\" tags)", n, t)
			}
			idx[i] = []int{f}
		}
	}
	for rows.Next() {
		var v R
		rv := reflect.ValueOf(&v).Elem()
		var dest []any
		if scalar {
			dest = []any{rv.Addr().Interface()}
		} else {
			dest = make([]any, len(idx))
			for i, f := range idx {
				dest[i] = rv.FieldByIndex(f).Addr().Interface()
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("db: scan into %s: %w", t, err)
		}
		if err := fn(v); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ---- observability

func (d *DB) namedSpan(ctx context.Context, name, query string) (context.Context, graft.Span) {
	if !graft.TracingEnabled() {
		return ctx, noSpan{}
	}
	return graft.StartSpan(ctx, graft.SpanClient, name,
		graft.StringAttr("db.system", d.dialect.Name()), graft.StringAttr("db.operation.name", operation(query)),
		graft.StringAttr("db.query.summary", name), graft.StringAttr("db.query.text", truncate(query, 500)))
}

// queryBuckets are the upper bounds of the per-query latency histogram.
var queryBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type queryStats struct {
	calls, errors atomic.Uint64
	sumNanos      atomic.Int64
	buckets       [14]atomic.Uint64 // len(queryBuckets)+1
}

func (s *queryStats) observe(d time.Duration, err error) {
	s.calls.Add(1)
	if err != nil && !errors.Is(err, context.Canceled) {
		s.errors.Add(1)
	}
	s.sumNanos.Add(int64(d))
	secs := d.Seconds()
	i := sort.SearchFloat64s(queryBuckets, secs)
	s.buckets[i].Add(1)
}

func (d *DB) namedMetrics() []graft.MetricSample {
	d.namedMu.RLock()
	defer d.namedMu.RUnlock()
	var out []graft.MetricSample
	names := make([]string, 0, len(d.namedQs))
	for n := range d.namedQs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := &d.namedQs[n].stats
		calls := s.calls.Load()
		if calls == 0 {
			continue
		}
		l := map[string]string{"driver": d.cfg.Driver, "query": n}
		counts := make([]uint64, len(s.buckets))
		for i := range s.buckets {
			counts[i] = s.buckets[i].Load()
		}
		out = append(out,
			graft.MetricSample{Name: "db_query_duration_seconds", Help: "Time spent in each named query.", Kind: graft.Histogram, Labels: l,
				Buckets: queryBuckets, BucketCounts: counts, Sum: time.Duration(s.sumNanos.Load()).Seconds(), Count: calls},
			graft.MetricSample{Name: "db_query_errors_total", Help: "Named queries that failed.", Kind: graft.Counter, Labels: l, Value: float64(s.errors.Load())})
	}
	return out
}
