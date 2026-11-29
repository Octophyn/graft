package web

// Regression tests for the review that graduated the response vocabulary,
// compression, pagination and uploads into the v1 promise
// (stabilization phase 1).

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/errs"
)

func TestResponseStatusesOutsideTheRangeAreA500(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/raw-low", Raw{Status: 99, Body: []byte("x")}, nil)
	respRoute(r, "/raw-high", Raw{Status: 600, Body: []byte("x")}, nil)
	respRoute(r, "/raw-ok", Raw{Status: 418, ContentType: "text/plain", Body: []byte("tea")}, nil)
	respRoute(r, "/stream-low", Stream{Status: 1, Body: strings.NewReader("x")}, nil)
	respRoute(r, "/stream-ok", Stream{Status: 206, Body: strings.NewReader("part")}, nil)
	respRoute(r, "/status-1xx", WithStatus[rUser]{Status: 103}, nil)
	for _, p := range []string{"/raw-low", "/raw-high", "/stream-low", "/status-1xx"} {
		if w := get(t, r, "GET", p); w.Code != 500 || !strings.Contains(w.Body.String(), `"status":"failure"`) {
			t.Errorf("%s: %d %s, want a 500 failure envelope", p, w.Code, w.Body)
		}
	}
	if w := get(t, r, "GET", "/raw-ok"); w.Code != 418 || w.Body.String() != "tea" {
		t.Errorf("raw: %d %q", w.Code, w.Body)
	}
	if w := get(t, r, "GET", "/stream-ok"); w.Code != 206 || w.Body.String() != "part" {
		t.Errorf("stream: %d %q", w.Code, w.Body)
	}
}

func TestCSVStreamWithoutRowsIsA500(t *testing.T) {
	r := NewRouter()
	respRoute(r, "/nil", CSVStream{Header: []string{"a"}}, nil)
	respRoute(r, "/ok", CSVStream{Header: []string{"a"}, Rows: iter.Seq2[[]string, error](func(yield func([]string, error) bool) {
		yield([]string{"1"}, nil)
	})}, nil)
	if w := get(t, r, "GET", "/nil"); w.Code != 500 {
		t.Errorf("nil rows: %d %s", w.Code, w.Body)
	}
	if w := get(t, r, "GET", "/ok"); w.Code != 200 || w.Body.String() != "a\n1\n" {
		t.Errorf("rows: %d %q", w.Code, w.Body)
	}
}

func TestETagsAreQuoted(t *testing.T) {
	for in, want := range map[string]string{
		`v1`: `"v1"`, `"v1"`: `"v1"`, `W/"v1"`: `W/"v1"`, `a"b`: `"ab"`, `"`: `""`, `W/`: `"W/"`,
	} {
		if got := quoteETag(in); got != want {
			t.Errorf("quoteETag(%q) = %q, want %q", in, got, want)
		}
	}
	r := NewRouter()
	respRoute(r, "/file", File{Content: strings.NewReader("hello"), Name: "h.txt", ETag: "v1"}, nil)
	respRoute(r, "/cached", Cached(rUser{1, "ada"}, time.Minute, "v2"), nil)
	if w := get(t, r, "GET", "/file"); w.Header().Get("ETag") != `"v1"` {
		t.Errorf("file etag: %q", w.Header().Get("ETag"))
	}
	if w := get(t, r, "GET", "/file", "If-None-Match", `"v1"`); w.Code != 304 {
		t.Errorf("file: an unquoted ETag must still answer conditional requests: %d", w.Code)
	}
	if w := get(t, r, "GET", "/cached"); w.Header().Get("ETag") != `"v2"` {
		t.Errorf("cached etag: %q", w.Header().Get("ETag"))
	}
	if w := get(t, r, "GET", "/cached", "If-None-Match", `W/"v2"`); w.Code != 304 {
		t.Errorf("cached: weak If-None-Match must match: %d", w.Code)
	}
}

func TestCachedMaxAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "max-age=0", 0: "max-age=0", 1500 * time.Millisecond: "max-age=1", time.Hour: "max-age=3600",
	} {
		if got := Cached(1, d, "").Header.Get("Cache-Control"); got != want {
			t.Errorf("Cached(%v): %q, want %q", d, got, want)
		}
	}
}

// Compress used inside a Recover (a group's own middleware, say) must not
// answer a panic with whatever the handler wrote before it.
func TestCompressLeavesAPanicToRecover(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	small := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"partial":`)
		panic("boom")
	})
	h := Recover(log)(Compress()(small))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "partial") || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("got %d %q %v, want an uncompressed 500 envelope", rec.Code, rec.Body, rec.Header())
	}

	// Once compressed bytes are on the wire the response is aborted, not completed.
	started := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, big)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	rec = httptest.NewRecorder()
	func() {
		defer func() {
			if p := recover(); p != http.ErrAbortHandler {
				t.Errorf("the panic must propagate: %v", p)
			}
		}()
		Compress()(started).ServeHTTP(rec, req)
	}()
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected a started gzip response: %v", rec.Header())
	}
	if _, err := io.ReadAll(mustGzip(t, rec.Body.Bytes())); err == nil {
		t.Fatal("an aborted gzip stream must not read as complete")
	}
}

func TestCompressNegativeMinBytes(t *testing.T) {
	rec := serve(t, jsonHandler(`{"a":1}`), nil, CompressMinBytes(-5))
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("a negative minimum is 0: %v", rec.Header())
	}
}

func TestNewOffsetNeverOverflows(t *testing.T) {
	for _, page := range []int{math.MaxInt, math.MaxInt / 2, math.MaxInt/20 + 2} {
		q := NewOffset(page, 20)
		if q.Offset() < 0 || q.Page < 1 {
			t.Errorf("page %d: offset %d, page %d", page, q.Offset(), q.Page)
		}
	}
	if q := NewOffset(3, 20); q.Offset() != 40 {
		t.Errorf("ordinary page: %d", q.Offset())
	}
}

func TestSortKeysRejectsDuplicates(t *testing.T) {
	for _, s := range []string{"name,name", "name,-name", "-id, id"} {
		if _, err := SortKeys(s, "id", "name"); err == nil {
			t.Errorf("%q: duplicates must be rejected", s)
		}
	}
	keys, err := SortKeys("name,-id", "id", "name")
	if err != nil || len(keys) != 2 || !keys[1].Desc {
		t.Errorf("%v %v", keys, err)
	}
}

func TestSafeFileName(t *testing.T) {
	for in, want := range map[string]string{
		"report.pdf": "report.pdf", "": "", "   ": "", ".": "", "..": "", "a/..": "", "a/.": "",
		"../../etc/passwd": "passwd", `C:\Users\x\cv.docx`: "cv.docx", "dir/": "", " spaced.txt ": "spaced.txt",
		"a\x00b\nc.txt": "abc.txt", "...": "...", "\u202eexe.txt": "\u202eexe.txt",
	} {
		if got := safeFileName(in); got != want {
			t.Errorf("safeFileName(%q) = %q, want %q", in, got, want)
		}
	}
}

func mustGzip(t *testing.T, b []byte) io.Reader {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	return zr
}

// A rule failure on a form field names it as the client sent it, like a parse
// failure does (and as the generated binder does).
func TestFormRuleViolationsUseFormNames(t *testing.T) {
	r := uploadRouter(t, Endpoint[uploadReq, uploadRes]{MaxBodyBytes: 1 << 20})
	ct, body := multipartBody(t, map[string][]string{"title": {strings.Repeat("x", 30)}, "count": {"99"}})
	w := post(r, ct, body)
	if w.Code != 422 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for _, want := range []string{`"field":"title"`, `"field":"count"`, `"field":"cover"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("missing %s: %s", want, w.Body)
		}
	}
	if strings.Contains(w.Body.String(), `"field":"Title"`) {
		t.Errorf("Go field name leaked into a violation: %s", w.Body)
	}
}

// A middleware that clones the request (r.WithContext, the usual way to add a
// context value) must not hide the matched route from AccessLog and tracing.
func TestRouteSurvivesARequestCloningMiddleware(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	r := NewRouter()
	r.Use(AccessLog(log))
	type ctxKey struct{}
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), ctxKey{}, 1)))
		})
	})
	Get(r, "/users/{id}", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, nil }})
	get(t, r, "GET", "/users/7")
	get(t, r, "GET", "/nowhere")
	logs := buf.String()
	if !strings.Contains(logs, `"route":"GET /users/{id}"`) {
		t.Fatalf("the route must be logged despite the clone: %s", logs)
	}
	if !strings.Contains(logs, `"route":"unmatched"`) {
		t.Fatalf("an unmatched request stays unmatched: %s", logs)
	}
}

func TestStreamLimitDefault(t *testing.T) {
	for in, want := range map[int]int{0: 1000, -1: 0, 5: 5} {
		if got := streamLimit(in); got != want {
			t.Errorf("streamLimit(%d) = %d, want %d", in, got, want)
		}
	}
	s := newSlots(streamLimit(2))
	r1, _ := s.acquire()
	_, _ = s.acquire()
	if _, err := s.acquire(); !errors.Is(err, ErrTooManyConnections) {
		t.Fatalf("the third connection must be refused: %v", err)
	}
	r1()
	if _, err := s.acquire(); err != nil {
		t.Fatalf("a released slot is reusable: %v", err)
	}
}

// Over HTTP/2 an SSE stream works (it only needs flushing), and a WebSocket
// upgrade, which needs to take over the connection, fails cleanly with a
// failure envelope instead of hanging or panicking.
func TestStreamsOverHTTP2(t *testing.T) {
	r := NewRouter()
	SSE(r, "/ticks", SSEEndpoint[Empty, Tick]{Run: func(ctx context.Context, _ Empty, send func(Tick) error) error {
		for i := range 3 {
			if err := send(Tick{N: i}); err != nil {
				return err
			}
		}
		return nil
	}})
	WebSocket(r, "/ws", WSEndpoint[Empty, string, string]{Run: func(context.Context, Empty, *WSConn[string, string]) error { return nil }})
	srv := httptest.NewUnstartedServer(r)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	client := srv.Client()

	res, err := client.Get(srv.URL + "/ticks")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.ProtoMajor != 2 || !strings.Contains(string(body), `"n":2`) {
		t.Fatalf("SSE over HTTP/2: proto %s, body %q", res.Proto, body)
	}

	// Go's client falls back to HTTP/1.1 for an upgrade, so the HTTP/2 case is
	// what the server sees there: a writer that cannot be taken over.
	req := httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	rec := httptest.NewRecorder() // not an http.Hijacker, like an HTTP/2 stream
	r.ServeHTTP(rec, req)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"code":"WEBSOCKET_HANDSHAKE"`) {
		t.Fatalf("an upgrade that cannot take over the connection must fail cleanly: %d %q", rec.Code, rec.Body)
	}
}

// The client of a 5xx sees "internal error"; the access log must say why, or
// the cause is lost. A 4xx is the client's fault and logs no cause.
func TestAccessLogRecordsTheCauseOfAServerError(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	r := NewRouter()
	r.Use(AccessLog(log), Recover(log))
	Get(r, "/broken", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) {
		return rUser{}, errors.New("database is locked (5) (SQLITE_BUSY)")
	}})
	Get(r, "/missing", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) {
		return rUser{}, errs.NotFound("USER_NOT_FOUND", "no such user")
	}})
	w := get(t, r, "GET", "/broken")
	if w.Code != 500 || strings.Contains(w.Body.String(), "SQLITE_BUSY") {
		t.Fatalf("the client gets a generic 500: %d %s", w.Code, w.Body)
	}
	get(t, r, "GET", "/missing")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("one line per request: %q", lines)
	}
	if !strings.Contains(lines[0], `"status":500`) || !strings.Contains(lines[0], `"error":"database is locked (5) (SQLITE_BUSY)"`) {
		t.Fatalf("the 500's cause must be logged: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"status":404`) || strings.Contains(lines[1], `"error"`) {
		t.Fatalf("a 4xx logs no cause: %s", lines[1])
	}
}
