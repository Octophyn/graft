package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func hit(r *Router, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestDeprecationHeaders(t *testing.T) {
	r := NewRouter()
	Get(r, "/old", Endpoint[Empty, text]{Name: "old", Public: true, Run: ping,
		Deprecated: &Deprecation{Since: "2026-01-01", Sunset: "2027-01-01", Replacement: "/new"}})
	Get(r, "/bare", Endpoint[Empty, text]{Name: "bare", Public: true, Run: ping, Deprecated: &Deprecation{}})
	Get(r, "/fresh", Endpoint[Empty, text]{Name: "fresh", Public: true, Run: ping})

	w := hit(r, "/old")
	if w.Code != 200 || w.Header().Get("Deprecation") != "@1767225600" ||
		w.Header().Get("Sunset") != "Fri, 01 Jan 2027 00:00:00 GMT" ||
		w.Header().Get("Link") != `</new>; rel="successor-version"` {
		t.Fatalf("code %d headers %v", w.Code, w.Header())
	}
	if w := hit(r, "/bare"); w.Header().Get("Deprecation") != "true" || w.Header().Get("Sunset") != "" {
		t.Fatalf("bare: %v", w.Header())
	}
	if w := hit(r, "/fresh"); w.Header().Get("Deprecation") != "" {
		t.Fatalf("fresh endpoint got %v", w.Header())
	}
}

func TestDeprecationBadDatePanics(t *testing.T) {
	for _, d := range []Deprecation{{Sunset: "2030"}, {Since: "soon"}} {
		func() {
			defer func() {
				if v := recover(); v == nil || !strings.Contains(v.(string), "not a date") {
					t.Fatalf("%+v: recovered %v", d, v)
				}
			}()
			Get(NewRouter(), "/x", Endpoint[Empty, text]{Run: ping, Deprecated: &d})
		}()
	}
}

func TestEnforceSunset(t *testing.T) {
	r := NewRouter()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	r.core.now = func() time.Time { return now }
	Get(r, "/old", Endpoint[Empty, text]{Name: "old", Public: true, Run: ping,
		Deprecated: &Deprecation{Sunset: "2027-01-01", Replacement: "orders.v2"}})

	if w := hit(r, "/old"); w.Code != 200 {
		t.Fatalf("not enforced by default: %d", w.Code)
	}
	r.EnforceSunset()
	w := hit(r, "/old")
	if w.Code != http.StatusGone || !strings.Contains(w.Body.String(), "ENDPOINT_SUNSET") ||
		w.Header().Get("Sunset") == "" {
		t.Fatalf("after sunset: %d %s %v", w.Code, w.Body, w.Header())
	}
	now = now.Add(-time.Second)
	if w := hit(r, "/old"); w.Code != 200 {
		t.Fatalf("before sunset: %d", w.Code)
	}
}

func TestVersionGroup(t *testing.T) {
	r := NewRouter()
	v1 := r.Version("v1", GroupTags("orders"), GroupDeprecated(Deprecation{Sunset: "2027-06-30"}))
	Get(v1, "/orders", Endpoint[Empty, text]{Name: "orders.v1", Public: true, Run: ping})
	Get(v1.Group("/admin"), "/x", Endpoint[Empty, text]{Name: "x", Public: true, Run: ping})
	Get(v1, "/own", Endpoint[Empty, text]{Name: "own", Public: true, Run: ping, Deprecated: &Deprecation{Replacement: "/v2/own"}})
	v2 := r.Version("v2")
	Get(v2, "/orders", Endpoint[Empty, text]{Name: "orders.v2", Public: true, Run: ping})
	Get(r, "/orders", Endpoint[Empty, text]{Name: "orders", Public: true, Run: ping})

	for name, want := range map[string]string{"orders.v1": "v1", "x": "v1", "orders.v2": "v2", "orders": ""} {
		if got := routeNamed(t, r, name).Version; got != want {
			t.Errorf("%s version = %q, want %q", name, got, want)
		}
	}
	if rt := routeNamed(t, r, "orders.v1"); rt.Pattern != "/v1/orders" || rt.Deprecated == nil || rt.Deprecated.Sunset != "2027-06-30" {
		t.Fatalf("%+v", rt)
	}
	if rt := routeNamed(t, r, "own"); rt.Deprecated.Sunset != "" || rt.Deprecated.Replacement != "/v2/own" {
		t.Fatalf("own deprecation should win: %+v", rt.Deprecated)
	}
	if hit(r, "/v1/orders").Header().Get("Sunset") == "" || hit(r, "/v2/orders").Header().Get("Deprecation") != "" ||
		hit(r, "/orders").Code != 200 {
		t.Fatal("headers or bare path wrong")
	}
	if hit(r, "/v3/orders").Code != 404 {
		t.Fatal("unknown version should 404")
	}
}

func TestVersionRejectsBadValue(t *testing.T) {
	for _, v := range []string{"", "a/b", "v 1"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("Version(%q) should panic", v)
				}
			}()
			NewRouter().Version(v)
		}()
	}
}
