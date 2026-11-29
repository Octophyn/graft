package web

import (
	"log/slog"
	"math/rand/v2"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// Middleware is the standard net/http middleware shape, so the wider Go
// ecosystem works unchanged.
type Middleware func(http.Handler) http.Handler

// statusWriter records status and size. It implements Unwrap so
// http.ResponseController (flush, deadlines, hijack) keeps working.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
	route  string // the matched pattern, recorded by the route (see recordRoute)
	cause  error  // why the response is a 5xx, recorded by WriteError (see recordCause)
}

// RouteRecorder is implemented by a ResponseWriter wrapper that wants to know
// which route the request matched ("GET /users/{id}"), for metrics and logs
// written after the handler returns. The router calls RecordRoute on every
// wrapper in the writer's Unwrap chain before the route's handler runs, so it
// works even when a middleware in between cloned the request (which hides the
// mux's Request.Pattern from the middleware outside it). Unmatched requests
// are not recorded.
//
// Internal: exported for the actuator's HTTP metrics and dev tools; not part
// of the stable API.
type RouteRecorder interface {
	RecordRoute(pattern string)
}

// RecordRoute implements RouteRecorder.
func (w *statusWriter) RecordRoute(pattern string) { w.route = pattern }

// recordRoute tells every RouteRecorder in w's Unwrap chain which pattern the
// request matched. The mux also sets Request.Pattern, but only on the request
// it was handed: a middleware that clones the request (r.WithContext, the
// usual way to add a context value) would hide it from AccessLog and tracing,
// which sit outside and would log every request as "unmatched". The writer is
// not cloned, and walking it allocates nothing.
func recordRoute(w http.ResponseWriter, pattern string) {
	for w != nil {
		if rr, ok := w.(RouteRecorder); ok {
			rr.RecordRoute(pattern)
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// recordCause notes on every statusWriter in w's Unwrap chain why the request
// failed with a server error, so AccessLog can log the cause the client is
// never shown. Like recordRoute, it survives request cloning and allocates
// nothing.
func recordCause(w http.ResponseWriter, err error) {
	for w != nil {
		if sw, ok := w.(*statusWriter); ok {
			sw.cause = err
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// routeOf is the request's matched pattern as recorded on sw, or as the mux
// set it on r.
func routeOf(sw *statusWriter, r *http.Request) string {
	if sw.route != "" {
		return sw.route
	}
	return r.Pattern
}

var writerPool = sync.Pool{New: func() any { return new(statusWriter) }}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func acquire(w http.ResponseWriter) *statusWriter {
	sw := writerPool.Get().(*statusWriter)
	*sw = statusWriter{ResponseWriter: w}
	return sw
}

func release(sw *statusWriter) {
	sw.ResponseWriter = nil
	writerPool.Put(sw)
}

// hdrRequestID is the canonical spelling of X-Request-ID. Header.Get canonicalises
// its argument, and for a key that is not already canonical ("X-Request-ID") that
// costs an allocation on every request.
const hdrRequestID = "X-Request-Id"

// RequestID propagates a sane incoming X-Request-ID or generates one, stores
// it in the context and echoes it in the response.
func RequestID() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(hdrRequestID)
			if !validRequestID(id) {
				id = newID()
			}
			w.Header()["X-Request-Id"] = []string{id}
			next.ServeHTTP(w, r.WithContext(graft.WithRequestID(r.Context(), id)))
		})
	}
}

func validRequestID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// newID returns 16 hex chars from the runtime's per-thread ChaCha8 generator:
// unique enough to correlate logs, and far cheaper than crypto/rand. It is
// not a secret and must not be used as a token.
func newID() string {
	const digits = "0123456789abcdef"
	n := rand.Uint64()
	var b [16]byte
	for i := 15; i >= 0; i-- {
		b[i] = digits[n&0xf]
		n >>= 4
	}
	return string(b[:])
}

// Recover turns panics into a 500 failure envelope and logs the stack. A
// panic after the response has started aborts the connection instead, so the
// client sees a broken transfer rather than a complete-looking one.
// http.ErrAbortHandler is passed through, as net/http expects.
//
// Recover also tracks whether the response has started, which lets the
// handlers inside it (and WriteError) avoid writing an envelope into a body
// that is already on the wire.
func Recover(log *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sw := acquire(w)
			defer func() {
				v := recover()
				wrote := sw.wrote
				release(sw)
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler {
					panic(v)
				}
				log.ErrorContext(r.Context(), "panic in handler", "panic", v, "stack", string(debug.Stack()))
				if wrote {
					panic(http.ErrAbortHandler) // response already started: no envelope can follow
				}
				WriteError(w, r, errs.Internal(nil))
			}()
			next.ServeHTTP(sw, r)
		})
	}
}

// AccessLog logs one structured line per request. It must sit inside
// RequestID (to log the id) and outside Recover (to log recovered 500s).
// A server error (5xx) written by WriteError carries an "error" attribute
// with its cause: the client sees only a generic message, so the log is
// where the reason is kept.
func AccessLog(log *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := acquire(w)
			defer release(sw)
			next.ServeHTTP(sw, r)
			route := routeOf(sw, r)          // the matched pattern; low-cardinality
			if route == "" || route == "/" { // "/" is the framework fallback (404/405)
				route = "unmatched"
			}
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			level := slog.LevelInfo
			if status >= 500 {
				level = slog.LevelError
			}
			attrs := [7]slog.Attr{
				slog.String("method", r.Method),
				slog.String("route", route),
				slog.String("path", r.URL.Path),
				slog.Int("status", status),
				slog.Int64("bytes", sw.bytes),
				slog.Duration("duration", time.Since(start)),
			}
			n := 6
			if sw.cause != nil && status >= 500 {
				attrs[n] = slog.String("error", sw.cause.Error())
				n++
			}
			log.LogAttrs(r.Context(), level, "request", attrs[:n]...)
		})
	}
}

// Shared header values. Capacity equals length, so a handler that calls
// Header().Add on one of these appends into a fresh slice instead of mutating
// shared state.
var (
	hdrNosniff    = []string{"nosniff"}[:1:1]
	hdrDeny       = []string{"DENY"}[:1:1]
	hdrNoReferrer = []string{"no-referrer"}[:1:1]
)

// SecureHeaders sets conservative defaults for API responses.
func SecureHeaders() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h["X-Content-Type-Options"] = hdrNosniff
			h["X-Frame-Options"] = hdrDeny
			h["Referrer-Policy"] = hdrNoReferrer
			next.ServeHTTP(w, r)
		})
	}
}

// BodyLimit caps request bodies; reading past the limit yields
// *http.MaxBytesError, which WriteError renders as 413.
func BodyLimit(max int64) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil && r.Body != http.NoBody {
				// an endpoint may replace the limit (Endpoint.MaxBodyBytes)
				r.Body = &limitedBody{ReadCloser: http.MaxBytesReader(w, r.Body, max), orig: r.Body}
			}
			next.ServeHTTP(w, r)
		})
	}
}
