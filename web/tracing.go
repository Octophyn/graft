package web

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/Octophyn/graft"
)

// Tracing starts a server span for every request when a tracer is installed
// (see graft.SetTracer; the otel module does it), continuing the trace of an
// incoming W3C "traceparent" header. The span is named "METHOD route" using the
// matched route pattern, never the raw path, so span names stay low-cardinality.
// With no tracer it costs one atomic load.
//
// Probe and scrape paths (/healthz, /readyz, /startupz, /metrics) are skipped by
// default: orchestrators hit them every few seconds and they are not worth a
// trace. Pass paths to TraceExcept to change the list.
func Tracing(opts ...TracingOption) Middleware {
	skip := map[string]bool{"/healthz": true, "/readyz": true, "/startupz": true, "/metrics": true}
	for _, o := range opts {
		o(skip)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !graft.TracingEnabled() || skip[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}
			serveTraced(w, r, r.Context(), next)
		})
	}
}

// serveTraced runs next inside a server span, on r with ctx (which may carry
// more than r's context: the router's request id). It makes the one request
// copy the span needs.
func serveTraced(w http.ResponseWriter, r *http.Request, ctx context.Context, next http.Handler) {
	if tp := r.Header.Get("Traceparent"); tp != "" {
		carrier := map[string]string{"traceparent": tp}
		if ts := r.Header.Get("Tracestate"); ts != "" {
			carrier["tracestate"] = ts
		}
		if b := r.Header.Get("Baggage"); b != "" {
			carrier["baggage"] = b
		}
		ctx = graft.ExtractContext(ctx, carrier)
	}
	ctx, span := graft.StartSpan(ctx, graft.SpanServer, r.Method,
		graft.StringAttr("http.request.method", r.Method), graft.StringAttr("url.path", r.URL.Path), graft.StringAttr("server.address", r.Host))
	req := r.WithContext(ctx) // the mux records the matched route on this request
	sw := acquire(w)
	finished := false
	defer func() {
		status := sw.status
		switch {
		case !finished: // a handler panicked; an outer Recover turns it into a 500
			status = http.StatusInternalServerError
		case status == 0:
			status = http.StatusOK
		}
		route := routeOf(sw, req)
		if _, path, ok := strings.Cut(route, " "); ok {
			route = path
		}
		if route == "" || route == "/" { // "/" is the framework's 404/405 fallback
			route = "unmatched"
		}
		span.SetName(r.Method + " " + route)
		span.SetAttrs(graft.StringAttr("http.route", route), graft.IntAttr("http.response.status_code", status))
		var err error
		if status >= 500 {
			err = fmt.Errorf("HTTP %d", status)
		}
		span.End(err)
		release(sw)
	}()
	next.ServeHTTP(sw, req)
	finished = true
}

// requestIDAndTracing is RequestID followed by Tracing, as the default router
// installs them, with one request copy instead of two when a request is traced.
func requestIDAndTracing() Middleware {
	skip := map[string]bool{"/healthz": true, "/readyz": true, "/startupz": true, "/metrics": true}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get(hdrRequestID)
			if !validRequestID(id) {
				id = newID()
			}
			w.Header()["X-Request-Id"] = []string{id}
			ctx := graft.WithRequestID(r.Context(), id)
			if !graft.TracingEnabled() || skip[r.URL.Path] {
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			serveTraced(w, r, ctx, next)
		})
	}
}

// TracingOption customises Tracing.
type TracingOption func(skip map[string]bool)

// TraceExcept replaces the default list of untraced paths.
func TraceExcept(paths ...string) TracingOption {
	return func(skip map[string]bool) {
		clear(skip)
		for _, p := range paths {
			skip[p] = true
		}
	}
}
