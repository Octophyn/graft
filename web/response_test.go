package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type rUser struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func get(t *testing.T, r *Router, method, path string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func respRoute[Res any](r *Router, path string, res Res, err error) {
	Get(r, path, Endpoint[Empty, Res]{Run: func(context.Context, Empty) (Res, error) { return res, err }})
}

func TestStatusHelpers(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/created", Created[rUser]{Body: rUser{1, "ada"}, Location: "/users/1"}, nil)
	respRoute(r, "/accepted", Accepted[rUser]{Body: rUser{2, "bob"}, StatusURL: "/jobs/9"}, nil)
	respRoute(r, "/empty-created", Created[Empty]{Location: "/x"}, nil)
	respRoute(r, "/nocontent", NoContent{}, nil)
	respRoute(r, "/teapot", WithStatus[rUser]{Status: 418, Body: rUser{3, "t"}}, nil)
	respRoute(r, "/badstatus", WithStatus[rUser]{Status: 99}, nil)

	w := get(t, r, "GET", "/created")
	if w.Code != 201 || w.Header().Get("Location") != "/users/1" || !strings.Contains(w.Body.String(), `"name":"ada"`) {
		t.Fatalf("created: %d %v %s", w.Code, w.Header(), w.Body)
	}
	w = get(t, r, "GET", "/accepted")
	if w.Code != 202 || w.Header().Get("Content-Location") != "/jobs/9" {
		t.Fatalf("accepted: %d %v", w.Code, w.Header())
	}
	w = get(t, r, "GET", "/empty-created")
	if w.Code != 201 || !strings.Contains(w.Body.String(), `"data":null`) || w.Header().Get("Location") != "/x" {
		t.Fatalf("empty created: %d %q", w.Code, w.Body)
	}
	if w = get(t, r, "GET", "/nocontent"); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"success","msg":"","code":"OK"`) || !strings.Contains(w.Body.String(), `"data":null`) {
		t.Fatalf("nocontent: %d", w.Code)
	}
	if w = get(t, r, "GET", "/teapot"); w.Code != 418 {
		t.Fatalf("withstatus: %d", w.Code)
	}
	if w = get(t, r, "GET", "/badstatus"); w.Code != 500 || problem(t, w).Code != "INTERNAL" {
		t.Fatalf("bad status must be a generic 500 problem: %d %v", w.Code, w.Header())
	}
}

func TestRedirects(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/found", Found("/to"), nil)
	respRoute(r, "/see", SeeOther("/to"), nil)
	respRoute(r, "/perm", PermanentRedirect("/to"), nil)
	respRoute(r, "/zero", Redirect{URL: "/to"}, nil)
	respRoute(r, "/bad", Redirect{URL: "/to", Status: 200}, nil)
	respRoute(r, "/nourl", Redirect{Status: 301}, nil)
	for path, want := range map[string]int{"/found": 302, "/see": 303, "/perm": 308, "/zero": 302, "/bad": 500, "/nourl": 500} {
		w := get(t, r, "GET", path)
		if w.Code != want {
			t.Errorf("%s: %d want %d", path, w.Code, want)
		}
		if want < 400 && w.Header().Get("Location") != "/to" {
			t.Errorf("%s: Location %q", path, w.Header().Get("Location"))
		}
		if want < 400 && !strings.Contains(w.Body.String(), `"status":"success"`) || want < 400 && !strings.Contains(w.Body.String(), `"data":{"location":"/to"}`) {
			t.Errorf("%s: a redirect carries a success envelope with the location: %s", path, w.Body)
		}
	}
}

func TestContentTypes(t *testing.T) {
	type doc struct {
		XMLName struct{} `xml:"doc"`
		A       string   `xml:"a"`
	}
	r := NewRouter()
	respRoute(r, "/text", Text("hi"), nil)
	respRoute(r, "/html", HTML("<b>hi</b>"), nil)
	respRoute(r, "/xml", XML[doc]{Body: doc{A: "x"}}, nil)
	respRoute(r, "/raw", Raw{Status: 203, ContentType: "image/png", Body: []byte{1, 2, 3}}, nil)
	respRoute(r, "/stream", Stream{ContentType: "text/x-log", Body: strings.NewReader("line1\n")}, nil)
	respRoute(r, "/nilstream", Stream{}, nil)

	check := func(path string, code int, ct, body string) {
		t.Helper()
		w := get(t, r, "GET", path)
		if w.Code != code || w.Header().Get("Content-Type") != ct || !strings.Contains(w.Body.String(), body) {
			t.Errorf("%s: %d %q %q", path, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	}
	check("/text", 200, "text/plain; charset=utf-8", "hi")
	check("/html", 200, "text/html; charset=utf-8", "<b>hi</b>")
	check("/xml", 200, "application/xml; charset=utf-8", "<?xml version")
	check("/raw", 203, "image/png", "\x01\x02\x03")
	check("/stream", 200, "text/x-log", "line1")
	check("/nilstream", 500, "application/json", `"code":"INTERNAL"`)
}

func TestCSV(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/csv", CSV{Filename: "a b.csv", Header: []string{"id", "name"}, Rows: [][]string{{"1", "a,b"}}}, nil)
	respRoute(r, "/csvs", CSVStream{Rows: func(yield func([]string, error) bool) {
		yield([]string{"1", "x"}, nil)
		yield([]string{"2", "y"}, nil)
	}}, nil)
	w := get(t, r, "GET", "/csv")
	if w.Body.String() != "id,name\n1,\"a,b\"\n" || !strings.Contains(w.Header().Get("Content-Disposition"), `filename="a b.csv"`) {
		t.Fatalf("csv: %q %v", w.Body, w.Header())
	}
	if w = get(t, r, "GET", "/csvs"); w.Body.String() != "1,x\n2,y\n" || w.Header().Get("Content-Disposition") != "" {
		t.Fatalf("csv stream: %q %v", w.Body, w.Header())
	}
}

func TestFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewRouter()
	respRoute(r, "/file", File{Path: path}, nil)
	respRoute(r, "/inline", File{Path: path, Inline: true, Name: "../../etc/pa\r\nsswd", ETag: `"v1"`}, nil)
	respRoute(r, "/content", File{Content: strings.NewReader("abc"), Name: "x.bin", ContentType: "application/x-thing"}, nil)
	respRoute(r, "/missing", File{Path: filepath.Join(dir, "nope")}, nil)
	respRoute(r, "/dir", File{Path: dir}, nil)
	respRoute(r, "/both", File{Path: path, Content: strings.NewReader("x")}, nil)
	respRoute(r, "/none", File{}, nil)

	w := get(t, r, "GET", "/file")
	if w.Code != 200 || w.Body.String() != "0123456789" || w.Header().Get("Content-Disposition") != `attachment; filename=report.txt` ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || w.Header().Get("Last-Modified") == "" {
		t.Fatalf("file: %d %v %q", w.Code, w.Header(), w.Body)
	}
	w = get(t, r, "GET", "/file", "Range", "bytes=2-4")
	if w.Code != 206 || w.Body.String() != "234" {
		t.Fatalf("range: %d %q", w.Code, w.Body)
	}
	w = get(t, r, "GET", "/inline")
	cd := w.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "inline") || strings.ContainsAny(cd, "\r\n/") || strings.Contains(cd, "..") || !strings.Contains(cd, "sswd") {
		t.Fatalf("filename not sanitized: %q", cd)
	}
	if w = get(t, r, "GET", "/inline", "If-None-Match", `"v1"`); w.Code != 304 {
		t.Fatalf("etag: %d", w.Code)
	}
	if w = get(t, r, "GET", "/content"); w.Body.String() != "abc" || w.Header().Get("Content-Type") != "application/x-thing" {
		t.Fatalf("content: %v %q", w.Header(), w.Body)
	}
	for _, p := range []string{"/missing", "/dir"} {
		if w = get(t, r, "GET", p); w.Code != 404 || !strings.Contains(w.Body.String(), "FILE_NOT_FOUND") {
			t.Fatalf("%s: %d %s", p, w.Code, w.Body)
		}
	}
	for _, p := range []string{"/both", "/none"} {
		if w = get(t, r, "GET", p); w.Code != 500 {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
}

func TestStreamClosesBody(t *testing.T) {
	c := &closeTracker{Reader: strings.NewReader("x")}
	r := NewRouter()
	respRoute(r, "/s", Stream{Body: c}, nil)
	get(t, r, "GET", "/s")
	if !c.closed {
		t.Fatal("Stream must close an io.Closer body")
	}
}

type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error { c.closed = true; return nil }

func TestDecorators(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/h", WithHeaders(rUser{1, "a"}, "X-A", "1", "x-b", "2", "dangling"), nil)
	respRoute(r, "/c", WithCookie(Created[rUser]{Body: rUser{1, "a"}, Location: "/u/1"}, &http.Cookie{Name: "s", Value: "v", HttpOnly: true}), nil)
	respRoute(r, "/cached", Cached(rUser{1, "a"}, 90*time.Second, `"v7"`), nil)
	respRoute(r, "/chain", WithHeaders(Text("t"), "X-A", "1").Cookie(&http.Cookie{Name: "a", Value: "b"}), nil)

	w := get(t, r, "GET", "/h")
	if w.Header().Get("X-A") != "1" || w.Header().Get("X-B") != "2" || w.Code != 200 || !strings.Contains(w.Body.String(), `"id":1`) {
		t.Fatalf("headers: %v %s", w.Header(), w.Body)
	}
	w = get(t, r, "GET", "/c")
	if w.Code != 201 || w.Header().Get("Location") != "/u/1" || !strings.Contains(w.Header().Get("Set-Cookie"), "s=v") {
		t.Fatalf("cookie+created: %d %v", w.Code, w.Header())
	}
	w = get(t, r, "GET", "/cached")
	if w.Header().Get("Cache-Control") != "max-age=90" || w.Header().Get("ETag") != `"v7"` || w.Code != 200 {
		t.Fatalf("cached: %v", w.Header())
	}
	for _, inm := range []string{`"v7"`, `W/"v7"`, `"a", "v7"`, `*`} {
		w = get(t, r, "GET", "/cached", "If-None-Match", inm)
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != `"v7"` {
			t.Errorf("If-None-Match %s: %d %q", inm, w.Code, w.Body)
		}
	}
	if w = get(t, r, "GET", "/cached", "If-None-Match", `"other"`); w.Code != 200 {
		t.Fatalf("mismatch: %d", w.Code)
	}
	if w = get(t, r, "POST", "/cached", "If-None-Match", `"v7"`); w.Code == 304 {
		t.Fatal("304 only for GET/HEAD")
	}
	w = get(t, r, "GET", "/chain")
	if w.Body.String() != "t" || w.Header().Get("X-A") != "1" || w.Header().Get("Set-Cookie") != "a=b" {
		t.Fatalf("chain: %v %q", w.Header(), w.Body)
	}
}

func TestResponderErrorBecomesProblem(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/e", Created[rUser]{}, errors.New("db down"))
	w := get(t, r, "GET", "/e")
	if w.Code != 500 || strings.Contains(w.Body.String(), "db down") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestDescriberInDescriptor(t *testing.T) {
	r := NewRouter()
	Post(r, "/users", Endpoint[Empty, Created[rUser]]{Name: "users.create", Run: func(context.Context, Empty) (Created[rUser], error) { return Created[rUser]{}, nil }})
	Get(r, "/export", Endpoint[Empty, CSV]{Name: "export", Run: func(context.Context, Empty) (CSV, error) { return CSV{}, nil }})
	Get(r, "/dl", Endpoint[Empty, File]{Name: "dl", Run: func(context.Context, Empty) (File, error) { return File{}, nil }})
	Get(r, "/go", Endpoint[Empty, Redirect]{Name: "go", Run: func(context.Context, Empty) (Redirect, error) { return Redirect{}, nil }})
	Get(r, "/cd", Endpoint[Empty, Decorated[Created[rUser]]]{Name: "cd", Run: func(context.Context, Empty) (Decorated[Created[rUser]], error) {
		return Decorated[Created[rUser]]{}, nil
	}})
	Get(r, "/plain", Endpoint[Empty, rUser]{Name: "plain", Run: func(context.Context, Empty) (rUser, error) { return rUser{}, nil }})
	d := r.Describe(AppDoc{Name: "t", Version: "1"}, Config{MaxBodyBytes: 1024})

	byName := map[string]EndpointDoc{}
	for _, e := range d.Endpoints {
		byName[e.Name] = e
	}
	succ := func(name string) ResponseDoc {
		for _, rd := range byName[name].Responses {
			if rd.Kind == "success" {
				return rd
			}
		}
		t.Fatalf("no success response for %s", name)
		return ResponseDoc{}
	}
	if s := succ("users.create"); s.Status != 201 || !strings.Contains(s.Type, "rUser") || s.ContentType != "" {
		t.Errorf("created: %+v", s)
	}
	if s := succ("export"); s.Status != 200 || s.ContentType != "text/csv" {
		t.Errorf("csv: %+v", s)
	}
	if s := succ("dl"); s.ContentType != "application/octet-stream" || len(byName["dl"].Responses) != 2 || byName["dl"].Responses[1].Status != 404 {
		t.Errorf("file: %+v", byName["dl"].Responses)
	}
	if s := succ("go"); s.Status != 302 || s.Type != "RedirectData" {
		t.Errorf("redirect: %+v", s)
	}
	if s := succ("cd"); s.Status != 201 {
		t.Errorf("decorated: %+v", s)
	}
	if s := succ("plain"); s.Status != 200 {
		t.Errorf("plain: %+v", s)
	}
}
