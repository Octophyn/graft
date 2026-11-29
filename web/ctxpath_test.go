package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestContextPath(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ContextPath = "myapp/"
	r := defaultRouter(cfg, slog.Default())
	ok := Endpoint[Empty, map[string]string]{Run: func(context.Context, Empty) (map[string]string, error) { return map[string]string{"a": "b"}, nil }}
	Get(r, "/orders", ok)
	Get(r.Group("/v1"), "/x", ok)
	Get(r, "/healthz", ok)
	for path, want := range map[string]int{"/myapp/orders": 200, "/myapp/v1/x": 200, "/orders": 404, "/healthz": 200, "/myapp/healthz": 404} {
		w := httptest.NewRecorder()
		r.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("%s = %d, want %d", path, w.Code, want)
		}
	}
	if got := r.Routes()[0].Pattern; got != "/myapp/orders" {
		t.Errorf("pattern = %q", got)
	}
}
