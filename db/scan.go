package db

import (
	"context"
	stdsql "database/sql"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"unicode"
)

// Rows are mapped to structs by column name: the column for a field is its
// Go name in snake_case (CreatedAt -> created_at, UserID -> user_id), or the
// name in its `db:"name"` tag (`db:"-"` leaves it out). Only exported fields
// are mapped. NULLs need pointer or sql.Null* fields.

// snake converts GoName to go_name, UserID to user_id.
func snake(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if unicode.IsUpper(c) {
			if i > 0 && (unicode.IsLower(r[i-1]) || unicode.IsDigit(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
				b.WriteByte('_')
			}
			c = unicode.ToLower(c)
		}
		b.WriteRune(c)
	}
	return b.String()
}

type column struct {
	name  string
	field int
}

type structPlan struct {
	cols   []column
	byName map[string]int // column name -> field index
}

var planCache sync.Map // reflect.Type -> *structPlan

func planFor(t reflect.Type) (*structPlan, error) {
	if p, ok := planCache.Load(t); ok {
		return p.(*structPlan), nil
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("db: %s is not a struct", t)
	}
	p := &structPlan{byName: map[string]int{}}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := snake(f.Name)
		if tag, _, _ := strings.Cut(f.Tag.Get("db"), ","); tag == "-" {
			continue
		} else if tag != "" {
			name = strings.ToLower(tag)
		}
		if prev, dup := p.byName[name]; dup {
			return nil, fmt.Errorf("db: %s: fields %s and %s both map to column %q", t, t.Field(prev).Name, f.Name, name)
		}
		p.byName[name] = i
		p.cols = append(p.cols, column{name, i})
	}
	if len(p.cols) == 0 {
		return nil, fmt.Errorf("db: %s has no exported fields", t)
	}
	planCache.Store(t, p)
	return p, nil
}

func scanRows[T any](rows *stdsql.Rows) ([]T, error) {
	defer rows.Close()
	t := reflect.TypeFor[T]()
	plan, err := planFor(t)
	if err != nil {
		return nil, err
	}
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	idx := make([]int, len(names))
	for i, n := range names {
		f, ok := plan.byName[strings.ToLower(n)]
		if !ok {
			return nil, fmt.Errorf("db: column %q has no field in %s (columns map to snake_case field names)", n, t)
		}
		idx[i] = f
	}
	var out []T
	for rows.Next() {
		var v T
		rv := reflect.ValueOf(&v).Elem()
		dest := make([]any, len(idx))
		for i, f := range idx {
			dest[i] = rv.Field(f).Addr().Interface()
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("db: scan into %s: %w", t, err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// QueryAll runs a query and maps every row to T. Returns an empty (nil) slice
// when there are no rows.
func QueryAll[T any](ctx context.Context, d *DB, query string, args ...any) ([]T, error) {
	rows, err := d.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return scanRows[T](rows)
}

// QueryOne runs a query and maps the first row to T. It returns ErrNotFound
// when there is no row.
func QueryOne[T any](ctx context.Context, d *DB, query string, args ...any) (T, error) {
	var zero T
	all, err := QueryAll[T](ctx, d, query, args...)
	if err != nil {
		return zero, err
	}
	if len(all) == 0 {
		return zero, ErrNotFound
	}
	return all[0], nil
}
