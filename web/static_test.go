package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func staticFS() fstest.MapFS {
	mod := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s), ModTime: mod} }
	return fstest.MapFS{
		"index.html":        f("<h1>home</h1>"),
		"app.js":            f("console.log('app')"),
		"app.js.br":         f("BROTLI"),
		"app.js.gz":         f("GZIP"),
		"style.css":         f("body{}"),
		"docs/index.html":   f("<h1>docs</h1>"),
		"empty/readme.txt":  f("no index here"),
		".env":              f("SECRET=1"),
		".git/config":       f("[core]"),
		"img/logo.svg":      f("<svg/>"),
		".well-known/x.txt": f("ok"),
	}
}

func staticGet(t *testing.T, h http.Handler, target string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestStaticServesFiles(t *testing.T) {
	r := NewRouter()
	Static(r, "/assets", staticFS())
	h := r.Handler()

	w := staticGet(t, h, "/assets/style.css")
	if w.Code != 200 || w.Body.String() != "body{}" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/css") ||
		w.Header().Get("Cache-Control") != "no-cache" || w.Header().Get("ETag") == "" {
		t.Fatalf("%d %q %v", w.Code, w.Body.String(), w.Header())
	}
	etag := w.Header().Get("ETag")
	if w2 := staticGet(t, h, "/assets/style.css", "If-None-Match", etag); w2.Code != http.StatusNotModified || w2.Body.Len() != 0 {
		t.Fatalf("a matching ETag is a 304: %d", w2.Code)
	}
	if w2 := staticGet(t, h, "/assets/style.css", "Range", "bytes=0-3"); w2.Code != http.StatusPartialContent || w2.Body.String() != "body" {
		t.Fatalf("range: %d %q", w2.Code, w2.Body.String())
	}
	for target, want := range map[string]string{"/assets": "<h1>home</h1>", "/assets/": "<h1>home</h1>", "/assets/docs/": "<h1>docs</h1>", "/assets/docs": "<h1>docs</h1>"} {
		if w := staticGet(t, h, target); w.Code != 200 || w.Body.String() != want {
			t.Errorf("%s: %d %q", target, w.Code, w.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodHead, "/assets/style.css", nil)
	hw := httptest.NewRecorder()
	h.ServeHTTP(hw, req)
	if hw.Code != 200 || hw.Body.Len() != 0 || hw.Header().Get("Content-Length") != "6" {
		t.Fatalf("HEAD: %d %d %v", hw.Code, hw.Body.Len(), hw.Header())
	}
}

func TestStaticPrecompressed(t *testing.T) {
	r := NewRouter()
	Static(r, "/", staticFS())
	h := r.Handler()
	for _, tc := range []struct{ accept, body, enc string }{
		{"gzip, deflate, br", "BROTLI", "br"},
		{"gzip", "GZIP", "gzip"},
		{"br;q=0, gzip", "GZIP", "gzip"},
		{"", "console.log('app')", ""},
		{"identity", "console.log('app')", ""},
	} {
		w := staticGet(t, h, "/app.js", "Accept-Encoding", tc.accept)
		if w.Code != 200 || w.Body.String() != tc.body || w.Header().Get("Content-Encoding") != tc.enc ||
			!strings.Contains(w.Header().Get("Content-Type"), "javascript") || w.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("Accept-Encoding %q: %d %q enc=%q %v", tc.accept, w.Code, w.Body.String(), w.Header().Get("Content-Encoding"), w.Header())
		}
	}
	// Each variant has its own ETag, so a cache never mixes them up.
	if a, b := staticGet(t, h, "/app.js", "Accept-Encoding", "br").Header().Get("ETag"), staticGet(t, h, "/app.js").Header().Get("ETag"); a == b {
		t.Fatal("the brotli and identity variants share an ETag")
	}
}

func TestStaticRefusals(t *testing.T) {
	r := NewRouter()
	Static(r, "/s", staticFS())
	h := r.Handler()
	for _, target := range []string{"/s/missing.css", "/s/.env", "/s/.git/config", "/s/.well-known/x.txt", "/s/empty/", "/s/%2e%2e/%2e%2e/etc/passwd", "/s/../../etc/passwd", "/s/docs/../.env"} {
		w := staticGet(t, h, target)
		if w.Code == 200 {
			t.Errorf("%s served: %q", target, w.Body.String())
		}
		if w.Code == 404 && !strings.Contains(w.Body.String(), `"FILE_NOT_FOUND"`) && strings.HasPrefix(target, "/s/") && !strings.Contains(target, "..") {
			t.Errorf("%s: a missing file is a failure envelope: %s", target, w.Body.String())
		}
	}
	r2 := NewRouter()
	Static(r2, "/s", staticFS(), StaticDotfiles(), StaticIndex(""))
	h2 := r2.Handler()
	if w := staticGet(t, h2, "/s/.well-known/x.txt"); w.Code != 200 {
		t.Fatalf("dotfiles allowed: %d", w.Code)
	}
	if w := staticGet(t, h2, "/s/docs/"); w.Code != 404 {
		t.Fatalf("no index file: a directory is a 404, never a listing: %d %q", w.Code, w.Body.String())
	}
}

func TestStaticSPAAndCache(t *testing.T) {
	r := NewRouter()
	Static(r, "/app", staticFS(), StaticSPA("index.html"), StaticCache(365*24*time.Hour, true))
	h := r.Handler()
	if w := staticGet(t, h, "/app/orders/42"); w.Code != 200 || w.Body.String() != "<h1>home</h1>" || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("a client-side route loads the app shell, always revalidated: %d %q %q", w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
	}
	if w := staticGet(t, h, "/app/missing.js"); w.Code != 404 {
		t.Fatalf("a missing asset stays 404: %d", w.Code)
	}
	if w := staticGet(t, h, "/app/img/logo.svg"); w.Code != 200 || w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

func TestStaticAuthFailsClosedAndStaysOutOfTheDescriptor(t *testing.T) {
	r := NewRouter()
	Static(r, "/private", staticFS(), StaticAuth(Authenticated()))
	if w := staticGet(t, r.Handler(), "/private/style.css"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "AUTH_NOT_CONFIGURED") {
		t.Fatalf("auth declared without a security module must fail closed: %d %s", w.Code, w.Body.String())
	}
	for _, rt := range r.Routes() {
		if strings.HasPrefix(rt.Pattern, "/private") && !rt.Internal {
			t.Fatalf("static routes are not API: %+v", rt)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a nil file system panics at registration")
		}
	}()
	Static(r, "/x", nil)
}
