package integration

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
)

// FindBy's conditions, LIKE escaping and stable sort behave the same on the
// real databases as on SQLite.
func TestRepositoryFindByOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, ctx := e.open(t, dsn, db.MigrationSet{}), context.Background()
		tbl := e.table(t, d, `CREATE TABLE {t} (id `+e.serial+`, title VARCHAR(200) NOT NULL, body `+e.text+`, created_at `+e.ts+` NOT NULL)`)
		r, err := db.NewRepository[note, int64](d, tbl)
		if err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		s := func(v string) *string { return &v }
		for _, n := range []note{
			{Title: "alpha", Body: s("first"), CreatedAt: base.Add(3 * time.Hour)},
			{Title: "beta", CreatedAt: base.Add(time.Hour)},
			{Title: "gamma", Body: s("100% done"), CreatedAt: base.Add(2 * time.Hour)},
			{Title: "beta", Body: s(`back\slash!`), CreatedAt: base.Add(4 * time.Hour)},
			{Title: "a_b", CreatedAt: base},
		} {
			if err := r.Insert(ctx, &n); err != nil {
				t.Fatal(err)
			}
		}
		find := func(q db.Query) string {
			t.Helper()
			ns, err := r.FindBy(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			out := make([]string, len(ns))
			for i, n := range ns {
				out[i] = n.Title
			}
			return strings.Join(out, ",")
		}
		for name, tc := range map[string]struct {
			q    db.Query
			want string
		}{
			"eq + sort desc":    {db.Query{Where: []db.Cond{db.Eq("title", "beta")}, Sort: []db.Order{db.Desc("created_at")}}, "beta,beta"},
			"null":              {db.Query{Where: []db.Cond{db.IsNull("body")}}, "beta,a_b"},
			"in + or":           {db.Query{Where: []db.Cond{db.Or(db.In("title", "alpha", "gamma"), db.Eq("title", "a_b"))}}, "alpha,gamma,a_b"},
			"contains _":        {db.Query{Where: []db.Cond{db.Contains("title", "_")}}, "a_b"},
			"contains %":        {db.Query{Where: []db.Cond{db.Contains("body", "0%")}}, "gamma"},
			"contains \\ and !": {db.Query{Where: []db.Cond{db.Contains("body", `h!`)}}, "beta"},
			"time range":        {db.Query{Where: []db.Cond{db.Ge("created_at", base.Add(2*time.Hour))}, Sort: []db.Order{db.Asc("created_at")}}, "gamma,alpha,beta"},
			"tiebreak + page":   {db.Query{Sort: []db.Order{db.Asc("title")}, Page: db.Page{Limit: 3, Offset: 1}}, "alpha,beta,beta"},
		} {
			if got := find(tc.q); got != tc.want {
				t.Errorf("%s: %q, want %q", name, got, tc.want)
			}
		}
		if n, err := r.CountBy(ctx, db.NotNull("body"), db.Ne("title", "alpha")); err != nil || n != 2 {
			t.Fatalf("CountBy: %d %v", n, err)
		}
		if _, err := r.FindBy(ctx, db.Query{Sort: []db.Order{db.Asc("title; DROP TABLE " + tbl)}}); !errors.Is(err, db.ErrInvalidQuery) {
			t.Fatal(err)
		}
	})
}
