package web

import (
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Decorated wraps any response body or Responder and adds headers, cookies and
// cache validators to it. Build one with WithHeaders, WithCookie or Cached and
// chain the methods:
//
//	return web.Cached(user, time.Minute, `"v`+user.Version+`"`).Cookie(c), nil
//
// The wrapped value is written as it would be on its own (a plain value as
// JSON, a Responder through its own Respond), so decorators compose with
// Created, File, CSV and the rest.
type Decorated[T any] struct {
	Body    T
	Header  http.Header
	Cookies []*http.Cookie

	etag string // set by Cached: enables 304 handling
}

// WithHeaders wraps res and sets the given header key/value pairs
// (k1, v1, k2, v2, ...). A trailing key without a value is ignored.
func WithHeaders[T any](res T, kv ...string) Decorated[T] {
	return Decorated[T]{Body: res}.Headers(kv...)
}

// WithCookie wraps res and sets a cookie.
func WithCookie[T any](res T, c *http.Cookie) Decorated[T] {
	return Decorated[T]{Body: res}.Cookie(c)
}

// Cached wraps res with Cache-Control: max-age and an optional ETag. When the
// request carries a matching If-None-Match (weak comparison, as RFC 9110
// requires for it), the response is a bodyless 304 and the wrapped value is
// not written. Only GET and HEAD requests are answered with 304. maxAge is
// rounded down to whole seconds and a negative one is 0; etag is an entity tag
// such as `"v3"` or `W/"v3"`, and quotes are added when missing.
func Cached[T any](res T, maxAge time.Duration, etag string) Decorated[T] {
	if etag != "" {
		etag = quoteETag(etag)
	}
	d := Decorated[T]{Body: res, etag: etag}
	d = d.Headers("Cache-Control", "max-age="+strconv.Itoa(max(0, int(maxAge/time.Second))))
	if etag != "" {
		d = d.Headers("ETag", etag)
	}
	return d
}

// Headers sets header key/value pairs (k1, v1, k2, v2, ...) and returns the
// decorated response. The receiver is not modified.
func (d Decorated[T]) Headers(kv ...string) Decorated[T] {
	h := d.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	d.Header = h
	return d
}

// Cookie adds a cookie and returns the decorated response.
func (d Decorated[T]) Cookie(c *http.Cookie) Decorated[T] {
	d.Cookies = append(append([]*http.Cookie(nil), d.Cookies...), c)
	return d
}

// Respond implements Responder.
func (d Decorated[T]) Respond(w http.ResponseWriter, r *http.Request) error {
	h := w.Header()
	for k, v := range d.Header {
		h[http.CanonicalHeaderKey(k)] = v
	}
	for _, c := range d.Cookies {
		if c != nil {
			http.SetCookie(w, c)
		}
	}
	if d.etag != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) && etagMatches(r.Header.Get("If-None-Match"), d.etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if resp, ok := any(d.Body).(Responder); ok {
		return resp.Respond(w, r)
	}
	return writeBody(w, r, http.StatusOK, "", d.Body)
}

// ResponseDocs implements Describer: the wrapped value's documentation.
func (Decorated[T]) ResponseDocs() []ResponseInfo {
	if inner := describeResponse(reflect.TypeFor[T]()); len(inner) > 0 {
		return inner
	}
	return []ResponseInfo{bodyInfo[T](http.StatusOK, "")}
}

// quoteETag makes tag a valid entity tag: `v3` becomes `"v3"`, while `"v3"`
// and `W/"v3"` are kept as they are.
func quoteETag(tag string) string {
	if strings.HasPrefix(tag, `"`) && strings.HasSuffix(tag, `"`) && len(tag) >= 2 ||
		strings.HasPrefix(tag, `W/"`) && strings.HasSuffix(tag, `"`) && len(tag) >= 4 {
		return tag
	}
	return `"` + strings.ReplaceAll(tag, `"`, "") + `"`
}

// etagMatches reports whether an If-None-Match header lists etag (weak
// comparison, "*" matches anything).
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	norm := func(s string) string { return strings.TrimPrefix(strings.TrimSpace(s), "W/") }
	want := norm(etag)
	for _, part := range strings.Split(header, ",") {
		if p := norm(part); p == "*" || p == want {
			return true
		}
	}
	return false
}
