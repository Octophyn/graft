package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nopWriter) WriteHeader(int)             {}

func hello(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }

func BenchmarkBareMux(b *testing.B) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello/{name}", hello)
	run(b, mux)
}

type helloReq2 struct{ Name Path[string] }

func helloEndpoint() Endpoint[helloReq2, Empty] {
	return Endpoint[helloReq2, Empty]{Status: 200, Run: func(context.Context, helloReq2) (Empty, error) { return Empty{}, nil }}
}

// Full production defaults: request id, access log (discarded), recover,
// secure headers, body limit.
func BenchmarkGraftDefaults(b *testing.B) {
	r := defaultRouter(Config{MaxBodyBytes: 1 << 20, AccessLog: true}, quietLog)
	Get(r, "/hello/{name}", helloEndpoint())
	run(b, r.Handler())
}

// Same, but without the per-request access-log line.
func BenchmarkGraftNoAccessLog(b *testing.B) {
	r := defaultRouter(Config{MaxBodyBytes: 1 << 20}, quietLog)
	Get(r, "/hello/{name}", helloEndpoint())
	run(b, r.Handler())
}

func run(b *testing.B, h http.Handler) {
	req := httptest.NewRequest("GET", "/hello/ada", nil)
	w := &nopWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		clear(w.h)
		h.ServeHTTP(w, req)
	}
}

type benchReq struct {
	ID    Path[int]
	Limit Query[int]
	Trace Header[string]
}

func (r *benchReq) Fields() []Decl {
	return []Decl{QueryParam(&r.Limit).Default(20).Range(1, 100)}
}

type benchRes struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Limit int    `json:"limit"`
}

// Typed GET: bind path+query+header, validate, handler, JSON response.
func BenchmarkTypedGet(b *testing.B) {
	r := NewRouter()
	Get(r, "/users/{id}", Endpoint[benchReq, benchRes]{
		Run: func(_ context.Context, q benchReq) (benchRes, error) {
			return benchRes{ID: q.ID.Value, Name: "ada", Limit: q.Limit.Value}, nil
		},
	})
	req := httptest.NewRequest("GET", "/users/7?limit=10", nil)
	req.Header.Set("X-Trace", "t")
	w := &nopWriter{h: http.Header{}}
	h := r.Handler()
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		h.ServeHTTP(w, req)
	}
}

type benchBody struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (c *benchBody) Fields() []Decl {
	return []Decl{Field(&c.Name).Required().MinLen(2), Field(&c.Email).Required().Email()}
}

type benchPost struct{ Body Body[benchBody] }

func BenchmarkTypedPostJSON(b *testing.B) {
	r := NewRouter()
	Post(r, "/users", Endpoint[benchPost, benchRes]{
		Run: func(_ context.Context, q benchPost) (benchRes, error) { return benchRes{Name: q.Body.Value.Name}, nil },
	})
	payload := `{"name":"Ada","email":"ada@example.com"}`
	w := &nopWriter{h: http.Header{}}
	h := r.Handler()
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		req := httptest.NewRequest("POST", "/users", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(w, req)
	}
}

// Hand-written equivalent of BenchmarkTypedGet, as the baseline.
func BenchmarkHandWrittenGet(b *testing.B) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		limit := 20
		if s := r.URL.Query().Get("limit"); s != "" {
			limit, _ = strconv.Atoi(s)
		}
		_ = r.Header.Get("X-Trace")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(benchRes{ID: id, Name: "ada", Limit: limit})
	})
	req := httptest.NewRequest("GET", "/users/7?limit=10", nil)
	req.Header.Set("X-Trace", "t")
	w := &nopWriter{h: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		mux.ServeHTTP(w, req)
	}
}
