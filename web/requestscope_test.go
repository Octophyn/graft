package web

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/Octophyn/graft/di"
)

type reqUOW struct{ closed bool }

func (u *reqUOW) Close() error { u.closed = true; return nil }

func TestRequestScope(t *testing.T) {
	c := di.New()
	if err := c.Provide(func() *reqUOW { return &reqUOW{} }, di.Transient()); err != nil {
		t.Fatal(err)
	}
	var f di.Factory[*reqUOW]
	if err := c.Provide(func(fa di.Factory[*reqUOW]) string { f = fa; return "" }); err != nil {
		t.Fatal(err)
	}
	if err := c.Build(); err != nil {
		t.Fatal(err)
	}
	var seen []*reqUOW
	r := NewRouter()
	r.Use(RequestScope(nil))
	Get(r, "/x", Endpoint[Empty, Empty]{Run: func(ctx context.Context, _ Empty) (Empty, error) {
		a, err := di.Scoped(ctx, f)
		if err != nil {
			return Empty{}, err
		}
		b, _ := di.Scoped(ctx, f) // another part of the same request
		if a != b {
			t.Error("one instance per request")
		}
		seen = append(seen, a)
		return Empty{}, nil
	}})
	h := r.Handler()
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
	}
	if len(seen) != 2 || seen[0] == seen[1] || !seen[0].closed || !seen[1].closed {
		t.Fatalf("each request has its own, closed when it ends: %+v", seen)
	}
}
