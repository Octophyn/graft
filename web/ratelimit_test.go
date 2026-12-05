package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func rlDo(h http.Handler, addr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/limited", nil)
	req.RemoteAddr = addr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestRateLimitWithoutGuard(t *testing.T) {
	r := NewRouter()
	Get(r, "/limited", Endpoint[Empty, Empty]{RateLimit: PerMinute(2),
		Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	h := r.Handler()
	for i := range 2 {
		if w := rlDo(h, "10.0.0.1:1000"); w.Code != 200 {
			t.Fatalf("request %d within the limit: %d", i, w.Code)
		}
	}
	w := rlDo(h, "10.0.0.1:2000") // another port, same address
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "RATE_LIMITED") {
		t.Fatalf("past the limit: %d %s", w.Code, w.Body)
	}
	if ra := w.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Fatalf("Retry-After: %q", ra)
	}
	if w := rlDo(h, "10.0.0.2:1000"); w.Code != 200 {
		t.Fatalf("another address has its own bucket: %d", w.Code)
	}

	var found bool
	for _, rt := range r.Routes() {
		if rt.Pattern == "/limited" {
			found = rt.RateLimit != nil
			for _, f := range rt.Fails {
				found = found && f.Code == "RATE_LIMITED"
			}
		}
	}
	if !found {
		t.Fatal("the route carries the limit and declares RATE_LIMITED")
	}
	d := r.Describe(AppDoc{}, Config{})
	var doc string
	for _, ep := range d.Endpoints {
		if ep.Behaviour != nil {
			doc = ep.Behaviour.RateLimit
		}
	}
	if doc != "2 per minute, burst 2, per caller" {
		t.Fatalf("descriptor: %q", doc)
	}
}

func TestRateLimitSpec(t *testing.T) {
	if s := PerSecond(10).WithBurst(20).CountByIP().String(); s != "10 per second, burst 20, per client IP" {
		t.Fatal(s)
	}
	base := PerHour(3)
	_ = base.WithBurst(9)
	_ = base.CountByIP()
	if base.Burst != 3 || base.ByIP {
		t.Fatal("WithBurst and CountByIP return copies")
	}
	if s := (&RateLimitSpec{Rate: 0.5, Burst: 1}).String(); s != "0.5 per second, burst 1, per caller" {
		t.Fatal(s)
	}
	for name, f := range map[string]func(){
		"PerMinute(0)": func() { PerMinute(0) },
		"WithBurst(0)": func() { PerSecond(1).WithBurst(0) },
		"zero rate": func() {
			Get(NewRouter(), "/x", Endpoint[Empty, Empty]{RateLimit: &RateLimitSpec{Burst: 1},
				Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}

func TestRateLimitOptionForHandle(t *testing.T) {
	r := NewRouter()
	Get(r, "/limited", Handle(func(context.Context, Empty) (Empty, error) { return Empty{}, nil }, RateLimit(PerMinute(1))))
	h := r.Handler()
	if w := rlDo(h, "10.0.0.1:1"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := rlDo(h, "10.0.0.1:1"); w.Code != http.StatusTooManyRequests {
		t.Fatal(w.Code)
	}
}
