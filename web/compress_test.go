package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(t *testing.T, h http.HandlerFunc, mod func(*http.Request), opts ...CompressOption) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	if mod != nil {
		mod(req)
	}
	rec := httptest.NewRecorder()
	Compress(opts...)(h).ServeHTTP(rec, req)
	return rec
}

func gunzip(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var big = strings.Repeat(`{"name":"graft","ok":true}`, 200)

func jsonHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}
}

func TestCompressLargeJSON(t *testing.T) {
	rec := serve(t, jsonHandler(big), nil)
	if rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("%v", rec.Header())
	}
	if rec.Body.Len() >= len(big)/2 || gunzip(t, rec) != big {
		t.Fatalf("compressed %d of %d bytes, round trip must be exact", rec.Body.Len(), len(big))
	}
	if rec.Header().Get("Content-Length") != "" {
		t.Fatal("the original Content-Length no longer applies")
	}
}

func TestCompressSkips(t *testing.T) {
	cases := map[string]struct {
		h   http.HandlerFunc
		mod func(*http.Request)
	}{
		"small body":         {jsonHandler(`{"a":1}`), nil},
		"no accept-encoding": {jsonHandler(big), func(r *http.Request) { r.Header.Del("Accept-Encoding") }},
		"gzip;q=0":           {jsonHandler(big), func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip;q=0, br") }},
		"head":               {jsonHandler(big), func(r *http.Request) { r.Method = "HEAD" }},
		"range":              {jsonHandler(big), func(r *http.Request) { r.Header.Set("Range", "bytes=0-10") }},
		"image": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, big)
		}, nil},
		"already encoded": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, big)
		}, nil},
		"event stream": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, big)
		}, nil},
		"no content": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }, nil},
		"not modified": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(304)
		}, nil},
		"known small length": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "7")
			_, _ = io.WriteString(w, `{"a":1}`)
		}, nil},
	}
	for name, c := range cases {
		rec := serve(t, c.h, c.mod)
		if ce := rec.Header().Get("Content-Encoding"); ce != "" && !(name == "already encoded" && ce == "br") {
			t.Errorf("%s: must not be compressed (%q)", name, ce)
		}
	}
}

func TestCompressKeepsBodyAndStatusWhenSkipping(t *testing.T) {
	rec := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"a":1}`)
	}, nil)
	if rec.Code != 201 || rec.Body.String() != `{"a":1}` || rec.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("%d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
}

func TestCompressStatusAndManySmallWrites(t *testing.T) {
	rec := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		for range 500 {
			_, _ = io.WriteString(w, "hello graft ")
		}
	}, nil)
	if rec.Code != 202 || rec.Header().Get("Content-Encoding") != "gzip" || gunzip(t, rec) != strings.Repeat("hello graft ", 500) {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

func TestCompressSniffsMissingContentType(t *testing.T) {
	rec := serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("plain text ", 300))
	}, nil)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("text sniffed as text/plain should compress: %v", rec.Header())
	}
}

func TestCompressWeakensStrongETag(t *testing.T) {
	rec := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"abc"`)
		_, _ = io.WriteString(w, big)
	}, nil)
	if rec.Header().Get("ETag") != `W/"abc"` {
		t.Fatalf("%q", rec.Header().Get("ETag"))
	}
}

func TestCompressFlushStreams(t *testing.T) {
	rec := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, "line1\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "line2\n")
	}, nil, CompressTypes(func(string) bool { return true }))
	if rec.Header().Get("Content-Encoding") != "gzip" || gunzip(t, rec) != "line1\nline2\n" || !rec.Flushed {
		t.Fatalf("%v flushed=%v", rec.Header(), rec.Flushed)
	}
}

func TestCompressOptions(t *testing.T) {
	rec := serve(t, jsonHandler(`{"a":"`+strings.Repeat("x", 100)+`"}`), nil, CompressMinBytes(50))
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("a lower minimum compresses smaller bodies")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("an invalid level must panic at setup")
		}
	}()
	Compress(CompressLevel(12))
}

func TestCompressIsOffUnlessConfigured(t *testing.T) {
	if DefaultConfig().Compression {
		t.Fatal("compression must be opt-in")
	}
	r := defaultRouter(Config{Compression: true, MaxBodyBytes: 1 << 20}, nil)
	if len(r.core.global) < 5 {
		t.Fatalf("expected Compress in the global chain: %d", len(r.core.global))
	}
}

func BenchmarkCompress1KB(b *testing.B) {
	h := Compress()(jsonHandler(big))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
}
