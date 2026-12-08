package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func seedNotes(t *testing.T) *Repository[Note, int64] {
	t.Helper()
	r, _ := noteRepo(t)
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	body := func(s string) *string { return &s }
	for i, n := range []Note{
		{Title: "alpha", Body: body("first"), CreatedAt: base.Add(3 * time.Hour)},
		{Title: "beta", CreatedAt: base.Add(1 * time.Hour)},
		{Title: "gamma", Body: body("100% done"), CreatedAt: base.Add(2 * time.Hour)},
		{Title: "beta", Body: body("again"), CreatedAt: base.Add(4 * time.Hour)},
		{Title: "a_b", CreatedAt: base},
	} {
		if err := r.Insert(ctx, &n); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	return r
}

func titles(ns []Note) string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.Title
	}
	return strings.Join(out, ",")
}

func ids(ns []Note) []int64 {
	out := make([]int64, len(ns))
	for i, n := range ns {
		out[i] = n.ID
	}
	return out
}

func TestFindByConditionsAndSort(t *testing.T) {
	r := seedNotes(t)
	ctx := context.Background()
	find := func(q Query) string {
		t.Helper()
		ns, err := r.FindBy(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return titles(ns)
	}
	for name, tc := range map[string]struct {
		q    Query
		want string
	}{
		"no conditions, by id":    {Query{}, "alpha,beta,gamma,beta,a_b"},
		"eq":                      {Query{Where: []Cond{Eq("title", "beta")}}, "beta,beta"},
		"ne":                      {Query{Where: []Cond{Ne("title", "beta")}}, "alpha,gamma,a_b"},
		"eq nil is null":          {Query{Where: []Cond{Eq("body", nil)}}, "beta,a_b"},
		"ne nil is not null":      {Query{Where: []Cond{Ne("body", nil)}}, "alpha,gamma,beta"},
		"range, anded":            {Query{Where: []Cond{Ge("id", 2), Lt("id", 4)}}, "beta,gamma"},
		"le gt":                   {Query{Where: []Cond{Le("id", 2), Gt("id", 1)}}, "beta"},
		"in":                      {Query{Where: []Cond{In("title", "alpha", "gamma", "zeta")}}, "alpha,gamma"},
		"empty in matches none":   {Query{Where: []Cond{In("title")}}, ""},
		"or":                      {Query{Where: []Cond{Or(Eq("title", "alpha"), IsNull("body"))}}, "alpha,beta,a_b"},
		"empty or matches none":   {Query{Where: []Cond{Or()}}, ""},
		"and inside or":           {Query{Where: []Cond{Or(And(Eq("title", "beta"), NotNull("body")), Eq("title", "alpha"))}}, "alpha,beta"},
		"like":                    {Query{Where: []Cond{Like("title", "%a")}}, "alpha,beta,gamma,beta"},
		"contains escapes _":      {Query{Where: []Cond{Contains("title", "_")}}, "a_b"},
		"contains escapes %":      {Query{Where: []Cond{Contains("body", "0%")}}, "gamma"},
		"sort desc":               {Query{Sort: []Order{Desc("created_at")}}, "beta,alpha,gamma,beta,a_b"},
		"sort then id tiebreaker": {Query{Sort: []Order{Asc("title")}}, "a_b,alpha,beta,beta,gamma"},
		"page":                    {Query{Sort: []Order{Asc("title")}, Page: Page{Limit: 2, Offset: 1}}, "alpha,beta"},
	} {
		if got := find(tc.q); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	// Equal sort keys are ordered by id, so pages never repeat or skip a row.
	ns, _ := r.FindBy(ctx, Query{Sort: []Order{Asc("title")}})
	if got := ids(ns); got[2] > got[3] {
		t.Fatalf("ties by id: %v", got)
	}
	ns, _ = r.FindBy(ctx, Query{Sort: []Order{Desc("id")}})
	if got := ids(ns); got[0] != 5 {
		t.Fatalf("sorting by id itself: %v", got)
	}

	if n, err := r.CountBy(ctx, Eq("title", "beta")); err != nil || n != 2 {
		t.Fatalf("CountBy: %d %v", n, err)
	}
	if n, err := r.CountBy(ctx); err != nil || n != 5 {
		t.Fatalf("CountBy all: %d %v", n, err)
	}
}

// A column name is never put into SQL unless the repository maps it.
func TestFindByRefusesUnknownColumns(t *testing.T) {
	r := seedNotes(t)
	ctx := context.Background()
	for name, q := range map[string]Query{
		"where": {Where: []Cond{Eq("title; DROP TABLE notes; --", "x")}},
		"sort":  {Sort: []Order{Asc("(SELECT 1)")}},
		"or":    {Where: []Cond{Or(Eq("title", "x"), Eq("nope", 1))}},
		"zero":  {Where: []Cond{{}}},
	} {
		_, err := r.FindBy(ctx, q)
		if !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := r.CountBy(ctx, Eq("nope", 1)); !errors.Is(err, ErrInvalidQuery) {
		t.Fatal(err)
	}
	if n, _ := r.CountBy(ctx); n != 5 {
		t.Fatal("the table is intact")
	}
}

func TestParseSort(t *testing.T) {
	got, err := ParseSort(" -created_at, title ,,+id", "created_at", "title", "id")
	if err != nil || len(got) != 3 || got[0] != Desc("created_at") || got[1] != Asc("title") || got[2] != Asc("id") {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := ParseSort("", "title"); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	_, err = ParseSort("-body", "title")
	var e interface{ Error() string }
	if !errors.Is(err, ErrInvalidQuery) || !errors.As(err, &e) {
		t.Fatalf("a column that is not allowed: %v", err)
	}
	if _, err := ParseSort("title"); !errors.Is(err, ErrInvalidQuery) {
		t.Fatal("no allowed columns allows nothing")
	}
}

func TestFindByIsTenantScoped(t *testing.T) {
	_, r := docRepo(t)
	for _, tc := range []struct{ tenant, title string }{{"acme", "a1"}, {"acme", "a2"}, {"globex", "g1"}} {
		if err := r.Insert(as(tc.tenant), &Doc{Title: tc.title}); err != nil {
			t.Fatal(err)
		}
	}
	docs, err := r.FindBy(as("acme"), Query{Where: []Cond{Or(Eq("title", "a2"), Eq("title", "g1"))}})
	if err != nil || len(docs) != 1 || docs[0].Title != "a2" {
		t.Fatalf("an Or cannot escape the tenant: %+v %v", docs, err)
	}
	if n, err := r.CountBy(as("globex")); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := r.FindBy(context.Background(), Query{}); !errors.Is(err, ErrNoTenant) {
		t.Fatalf("no tenant: %v", err)
	}
}
