package bench

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// scenario is one request every framework must answer the same way.
type scenario struct {
	name, method, target, body string
	header                     map[string]string
}

const goodOrder = `{"name":"Ada Lovelace","email":"ada@example.com","qty":3,"tags":["a","b"]}`

var scenarios = []scenario{
	{"hello", "GET", "/hello", "", nil},
	{"param", "GET", "/p/7", "", nil},
	{"typed", "GET", "/users/7?limit=10", "", map[string]string{"X-Trace": "t-1"}},
	{"order", "POST", "/users/7/orders", goodOrder, map[string]string{"Content-Type": "application/json"}},
}

// invalid requests: every framework must refuse them with a client error.
var rejected = []scenario{
	{"id zero", "GET", "/p/0", "", nil},
	{"id not a number", "GET", "/users/abc", "", nil},
	{"limit too big", "GET", "/users/7?limit=1000", "", nil},
	{"limit not a number", "GET", "/users/7?limit=lots", "", nil},
	{"name too short", "POST", "/users/7/orders", `{"name":"A","email":"ada@example.com","qty":3}`, map[string]string{"Content-Type": "application/json"}},
	{"bad email", "POST", "/users/7/orders", `{"name":"Ada","email":"nope","qty":3}`, map[string]string{"Content-Type": "application/json"}},
	{"qty zero", "POST", "/users/7/orders", `{"name":"Ada","email":"ada@example.com","qty":0}`, map[string]string{"Content-Type": "application/json"}},
	{"too many tags", "POST", "/users/7/orders", `{"name":"Ada","email":"ada@example.com","qty":1,"tags":["1","2","3","4","5","6"]}`, map[string]string{"Content-Type": "application/json"}},
	{"malformed json", "POST", "/users/7/orders", `{"name":`, map[string]string{"Content-Type": "application/json"}},
}

func (s scenario) request() *http.Request {
	var body io.Reader
	if s.body != "" {
		body = bytes.NewReader([]byte(s.body))
	}
	r := httptest.NewRequest(s.method, s.target, body)
	for k, v := range s.header {
		r.Header.Set(k, v)
	}
	return r
}

// TestFrameworksAgree is the foundation of the comparison: the frameworks do the
// same work and give the same answers, so the benchmarks measure the framework.
func TestFrameworksAgree(t *testing.T) {
	for _, sc := range scenarios {
		var want any
		for _, h := range Handlers() {
			rec := httptest.NewRecorder()
			h.H.ServeHTTP(rec, sc.request())
			if rec.Code != 200 {
				t.Fatalf("%s/%s: status %d: %s", sc.name, h.Name, rec.Code, rec.Body)
			}
			var got any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("%s/%s: %v: %s", sc.name, h.Name, err, rec.Body)
			}
			if m, ok := got.(map[string]any); ok {
				delete(m, "request_id") // generated per request by graft+defaults
			}
			if want == nil {
				want = got
			} else if !reflect.DeepEqual(got, want) {
				t.Errorf("%s/%s answered %v, the others %v", sc.name, h.Name, got, want)
			}
		}
	}
	for _, sc := range rejected {
		for _, h := range Handlers() {
			rec := httptest.NewRecorder()
			h.H.ServeHTTP(rec, sc.request())
			if rec.Code < 400 || rec.Code >= 500 {
				t.Errorf("%s/%s: %q must be a client error, got %d: %s", sc.name, h.Name, sc.target, rec.Code, rec.Body)
			}
		}
	}
}

func TestFiberAgrees(t *testing.T) {
	app := Fiber()
	for _, sc := range scenarios {
		resp, err := app.Test(sc.request(), -1)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		rec := httptest.NewRecorder()
		Stdlib().ServeHTTP(rec, sc.request())
		var a, b any
		_ = json.Unmarshal(body, &a)
		_ = json.Unmarshal(rec.Body.Bytes(), &b)
		if resp.StatusCode != 200 || !reflect.DeepEqual(a, b) {
			t.Errorf("%s: fiber answered %d %s, stdlib %s", sc.name, resp.StatusCode, body, rec.Body)
		}
	}
	for _, sc := range rejected {
		resp, _ := app.Test(sc.request(), -1)
		if resp.StatusCode < 400 || resp.StatusCode >= 500 {
			t.Errorf("%s: fiber answered %d, want a client error", sc.name, resp.StatusCode)
		}
	}
}

// ---- micro-benchmarks: the handler alone, with no network or server around it.
//
// go test -run='^$' -bench=. -benchmem -cpu=1 -count=10 -shuffle=on | benchstat -col /fw -

type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nopWriter) WriteHeader(int)             {}

// rewind is a request body that can be reused: resetting it costs no allocation,
// so the benchmark measures the framework and not the test's own bookkeeping.
type rewind struct {
	b []byte
	r *bytes.Reader
}

func (r *rewind) Read(p []byte) (int, error) { return r.r.Read(p) }
func (r *rewind) Close() error               { return nil }
func (r *rewind) reset()                     { r.r.Reset(r.b) }

func BenchmarkMicro(b *testing.B) {
	for _, sc := range scenarios {
		for _, fw := range Handlers() {
			b.Run("sc="+sc.name+"/fw="+fw.Name, func(b *testing.B) {
				req := sc.request()
				var body *rewind
				if sc.body != "" {
					body = &rewind{b: []byte(sc.body), r: bytes.NewReader(nil)}
					req.Body, req.ContentLength = body, int64(len(sc.body))
				}
				w := &nopWriter{h: http.Header{}}
				b.ReportAllocs()
				for b.Loop() {
					clear(w.h)
					if body != nil {
						body.reset()
					}
					fw.H.ServeHTTP(w, req)
				}
			})
		}
	}
}
