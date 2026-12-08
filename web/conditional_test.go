package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type versioned struct {
	ID      int    `json:"id"`
	Version string `json:"version"`
}

func condDo(t *testing.T, h http.Handler, method, target string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestEndpointETag(t *testing.T) {
	r := NewRouter()
	current := versioned{ID: 1, Version: "v3"}
	Get(r, "/doc", Endpoint[Empty, versioned]{
		Run:  func(context.Context, Empty) (versioned, error) { return current, nil },
		ETag: func(v versioned) string { return v.Version },
	})
	Post(r, "/doc", Endpoint[Empty, versioned]{
		Run:  func(context.Context, Empty) (versioned, error) { return current, nil },
		ETag: func(v versioned) string { return v.Version },
	})
	h := r.Handler()
	w := condDo(t, h, "GET", "/doc")
	if w.Code != 200 || w.Header().Get("ETag") != `"v3"` || !strings.Contains(w.Body.String(), `"v3"`) {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	for _, inm := range []string{`"v3"`, `W/"v3"`, `"v1", "v3"`, `*`} {
		if w := condDo(t, h, "GET", "/doc", "If-None-Match", inm); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != `"v3"` {
			t.Errorf("If-None-Match %s: %d %q", inm, w.Code, w.Body)
		}
	}
	if w := condDo(t, h, "GET", "/doc", "If-None-Match", `"v2"`); w.Code != 200 {
		t.Fatalf("a stale tag gets the body: %d", w.Code)
	}
	if w := condDo(t, h, "HEAD", "/doc", "If-None-Match", `"v3"`); w.Code != http.StatusNotModified {
		t.Fatalf("HEAD: %d", w.Code)
	}
	// A write carries the new tag but is never answered 304.
	if w := condDo(t, h, "POST", "/doc", "If-None-Match", `"v3"`); w.Code != 200 || w.Header().Get("ETag") != `"v3"` {
		t.Fatalf("POST: %d %v", w.Code, w.Header())
	}
}

func TestEndpointAutoETag(t *testing.T) {
	r := NewRouter()
	r.Use(RequestID()) // every envelope carries its own request id
	var version atomic.Value
	version.Store("a")
	Get(r, "/auto", Endpoint[Empty, versioned]{AutoETag: true,
		Run: func(context.Context, Empty) (versioned, error) { return versioned{1, version.Load().(string)}, nil }})
	h := r.Handler()
	first := condDo(t, h, "GET", "/auto")
	second := condDo(t, h, "GET", "/auto")
	tag := first.Header().Get("ETag")
	if !strings.HasPrefix(tag, `W/"`) || tag != second.Header().Get("ETag") || first.Body.String() == second.Body.String() {
		t.Fatalf("the same data has the same tag although the envelopes (request ids) differ: %q %q", tag, second.Header().Get("ETag"))
	}
	if w := condDo(t, h, "GET", "/auto", "If-None-Match", tag); w.Code != http.StatusNotModified {
		t.Fatalf("unchanged data: %d", w.Code)
	}
	version.Store("b")
	if w := condDo(t, h, "GET", "/auto", "If-None-Match", tag); w.Code != 200 || w.Header().Get("ETag") == tag {
		t.Fatalf("changed data: %d %q", w.Code, w.Header().Get("ETag"))
	}
}

func TestRequireIfMatchAndIfMatch(t *testing.T) {
	r := NewRouter()
	current := "v7"
	Put(r, "/doc", Endpoint[Empty, versioned]{RequireIfMatch: true,
		ETag: func(v versioned) string { return v.Version },
		Run: func(ctx context.Context, _ Empty) (versioned, error) {
			if ok, present := IfMatch(ctx, current); !present || !ok {
				return versioned{}, ErrPreconditionFailed
			}
			return versioned{1, "v8"}, nil
		}})
	h := r.Handler()
	if w := condDo(t, h, "PUT", "/doc"); w.Code != http.StatusPreconditionRequired || !strings.Contains(w.Body.String(), "PRECONDITION_REQUIRED") {
		t.Fatalf("no If-Match: %d %s", w.Code, w.Body)
	}
	if w := condDo(t, h, "PUT", "/doc", "If-Match", `"v7"`); w.Code != 200 || w.Header().Get("ETag") != `"v8"` {
		t.Fatalf("the current version: %d %s", w.Code, w.Body)
	}
	for _, im := range []string{`"v6"`, `W/"v7"`} {
		if w := condDo(t, h, "PUT", "/doc", "If-Match", im); w.Code != http.StatusPreconditionFailed || !strings.Contains(w.Body.String(), "PRECONDITION_FAILED") {
			t.Errorf("If-Match %s (stale, or weak: never matches): %d", im, w.Code)
		}
	}
	if w := condDo(t, h, "PUT", "/doc", "If-Match", `"v1", *`); w.Code != 200 {
		t.Fatalf("*: %d", w.Code)
	}
	var codes []string
	for _, rt := range r.Routes() {
		if rt.Method == "PUT" {
			for _, f := range rt.Fails {
				codes = append(codes, f.Code)
			}
		}
	}
	if strings.Join(codes, ",") != "PRECONDITION_REQUIRED,PRECONDITION_FAILED" {
		t.Fatalf("RequireIfMatch declares its errors for the docs: %v", codes)
	}
	if _, present := IfMatch(context.Background(), "v1"); present {
		t.Fatal("no header, not present")
	}
}

func TestConditionalOptionsForHandle(t *testing.T) {
	r := NewRouter()
	run := func(context.Context, Empty) (versioned, error) { return versioned{1, "v1"}, nil }
	Get(r, "/a", Handle(run, ETagFrom(func(v versioned) string { return v.Version })))
	Get(r, "/b", Handle(run, AutoETag()))
	Put(r, "/c", Handle(run, RequireIfMatch()))
	h := r.Handler()
	if w := condDo(t, h, "GET", "/a", "If-None-Match", `"v1"`); w.Code != http.StatusNotModified {
		t.Fatalf("ETagFrom: %d", w.Code)
	}
	if w := condDo(t, h, "GET", "/b"); !strings.HasPrefix(w.Header().Get("ETag"), `W/"`) {
		t.Fatalf("AutoETag: %v", w.Header())
	}
	if w := condDo(t, h, "PUT", "/c"); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("RequireIfMatch: %d", w.Code)
	}
	defer func() {
		if p := recover(); p == nil || !strings.Contains(p.(string), "ETagFrom") {
			t.Fatalf("a mismatched ETagFrom panics when the endpoint is built: %v", p)
		}
	}()
	Handle(run, ETagFrom(func(s string) string { return s }))
}
