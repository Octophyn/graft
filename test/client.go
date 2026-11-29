package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/Octophyn/graft/web"
)

// Request is a request to the application, built fluently and sent in-process
// (no network). Sending happens at the first Expect* call, or Do.
type Request struct {
	a      *App
	method string
	target string
	query  url.Values
	header http.Header
	body   []byte
}

// GET starts a GET request.
func (a *App) GET(path string) *Request { return a.Request(http.MethodGet, path) }

// POST starts a POST request.
func (a *App) POST(path string) *Request { return a.Request(http.MethodPost, path) }

// PUT starts a PUT request.
func (a *App) PUT(path string) *Request { return a.Request(http.MethodPut, path) }

// PATCH starts a PATCH request.
func (a *App) PATCH(path string) *Request { return a.Request(http.MethodPatch, path) }

// DELETE starts a DELETE request.
func (a *App) DELETE(path string) *Request { return a.Request(http.MethodDelete, path) }

// Request starts a request with any method.
func (a *App) Request(method, path string) *Request {
	return &Request{a: a, method: method, target: path, query: url.Values{}, header: http.Header{}}
}

// Query adds a query parameter.
func (r *Request) Query(key, value string) *Request { r.query.Add(key, value); return r }

// Header sets a request header.
func (r *Request) Header(key, value string) *Request { r.header.Set(key, value); return r }

// Tenant names the tenant the request acts in, through the X-Tenant header (the
// tenancy module's default; use Header for another name).
func (r *Request) Tenant(id string) *Request { return r.Header("X-Tenant", id) }

// Bearer sets an Authorization: Bearer header.
func (r *Request) Bearer(token string) *Request { return r.Header("Authorization", "Bearer "+token) }

// Cookie adds a cookie.
func (r *Request) Cookie(name, value string) *Request {
	r.header.Add("Cookie", (&http.Cookie{Name: name, Value: value}).String())
	return r
}

// JSON sets the body to v encoded as JSON.
func (r *Request) JSON(v any) *Request {
	b, err := json.Marshal(v)
	if err != nil {
		r.a.t.Fatalf("test: encoding the request body: %v", err)
	}
	r.header.Set("Content-Type", "application/json")
	r.body = b
	return r
}

// Body sets a raw body and its content type.
func (r *Request) Body(contentType string, body string) *Request {
	r.header.Set("Content-Type", contentType)
	r.body = []byte(body)
	return r
}

// Do sends the request and returns the response without asserting anything.
func (r *Request) Do() *Response {
	t := r.a.t
	t.Helper()
	if r.a.router == nil {
		t.Fatal("test: the application has no *web.Router: install web.Module()")
	}
	target := r.target
	if len(r.query) > 0 {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + r.query.Encode()
	}
	req := httptest.NewRequest(r.method, target, bytes.NewReader(r.body))
	for k, v := range r.header {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	r.a.router.ServeHTTP(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return &Response{a: r.a, Method: r.method, Path: req.URL.Path, Status: res.StatusCode, Header: res.Header, Body: body}
}

// ExpectStatus sends the request and fails the test, showing the body, unless
// the status is code.
func (r *Request) ExpectStatus(code int) *Response {
	r.a.t.Helper()
	return r.Do().ExpectStatus(code)
}

// Response is what the application answered.
type Response struct {
	a      *App
	Method string
	Path   string
	Status int
	Header http.Header
	Body   []byte
}

// ExpectStatus fails the test, showing the body, unless the status is code.
func (r *Response) ExpectStatus(code int) *Response {
	r.a.t.Helper()
	if r.Status != code {
		r.a.t.Fatalf("test: %s %s answered %d, want %d\n%s", r.Method, r.Path, r.Status, code, r.Text())
	}
	return r
}

// ExpectHeader fails unless the response header equals want.
func (r *Response) ExpectHeader(key, want string) *Response {
	r.a.t.Helper()
	if got := r.Header.Get(key); got != want {
		r.a.t.Fatalf("test: header %s = %q, want %q", key, got, want)
	}
	return r
}

// Text returns the body as a string.
func (r *Response) Text() string { return string(r.Body) }

// JSON decodes the data of the response envelope (see web.Envelope) into v,
// failing the test if the body is not an envelope or its data does not fit v.
// It works for successes and failures alike; use Envelope for the other
// fields.
func (r *Response) JSON(v any) *Response {
	r.a.t.Helper()
	env := r.Envelope()
	if err := json.Unmarshal(env.Data, v); err != nil {
		r.a.t.Fatalf("test: decoding the response data into %T: %v\n%s", v, err, r.Text())
	}
	return r
}

// Envelope decodes the response envelope, failing the test if the body is not
// one. Data is left raw: decode it with JSON, or json.Unmarshal it yourself.
func (r *Response) Envelope() web.Envelope[json.RawMessage] {
	r.a.t.Helper()
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		r.a.t.Fatalf("test: content type %q, want application/json\n%s", ct, r.Text())
	}
	var env web.Envelope[json.RawMessage]
	if err := json.Unmarshal(r.Body, &env); err != nil {
		r.a.t.Fatalf("test: the body is not a response envelope: %v\n%s", err, r.Text())
	}
	if env.Status != web.StatusSuccess && env.Status != web.StatusFailure {
		r.a.t.Fatalf("test: envelope status %q, want success or failure\n%s", env.Status, r.Text())
	}
	return env
}

// ExpectBodyContains fails unless the body contains s.
func (r *Response) ExpectBodyContains(s string) *Response {
	r.a.t.Helper()
	if !strings.Contains(r.Text(), s) {
		r.a.t.Fatalf("test: the body does not contain %q:\n%s", s, r.Text())
	}
	return r
}

// ExpectError fails unless the response is a failure envelope with the given
// code (see errs.Error.Code) and an error status (400 or more).
func (r *Response) ExpectError(code string) *Response {
	r.a.t.Helper()
	env := r.Envelope()
	if env.Status != web.StatusFailure || r.Status < 400 {
		r.a.t.Fatalf("test: %d %s answered %q, want a failure\n%s", r.Status, r.Path, env.Status, r.Text())
	}
	if env.Code != code {
		r.a.t.Fatalf("test: error code %q, want %q\n%s", env.Code, code, r.Text())
	}
	return r
}

// ExpectProblem is ExpectError.
//
// Deprecated: errors are no longer problem+json documents; use ExpectError.
func (r *Response) ExpectProblem(code string) *Response {
	r.a.t.Helper()
	return r.ExpectError(code)
}

func (r *Response) String() string { return fmt.Sprintf("%s %s -> %d", r.Method, r.Path, r.Status) }
