package actuator

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Developer tools: a dev UI at /_graft/ and the data behind it (recent requests,
// SQL queries and outbound calls with their timings). They exist only when the
// app runs under `graft dev` (devtools: auto) or when actuator.devtools is "on",
// and are refused in the prod profile: they keep request metadata in memory and
// expose internals.

//go:embed devui
var devUI embed.FS

const devRing = 300 // entries kept per list

// RequestEntry is one handled request.
//
// Experimental: dev tools data; the shape may change.
type RequestEntry struct {
	ID         int64     `json:"id"`
	Time       time.Time `json:"time"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Route      string    `json:"route"`
	Status     int       `json:"status"`
	DurationMs float64   `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	RequestID  string    `json:"request_id,omitempty"`
	TraceID    string    `json:"trace_id,omitempty"`
	Remote     string    `json:"remote,omitempty"`
}

// SpanEntry is a finished unit of work inside a request: a SQL statement, an
// outbound HTTP call, a job, a message.
//
// Experimental: dev tools data; the shape may change.
type SpanEntry struct {
	ID         int64          `json:"id"`
	Time       time.Time      `json:"time"`
	Name       string         `json:"name"`
	Kind       string         `json:"kind"`
	Query      string         `json:"query,omitempty"` // SQL text, for database spans
	DurationMs float64        `json:"duration_ms"`
	Error      string         `json:"error,omitempty"`
	Attrs      map[string]any `json:"attrs,omitempty"`
	RequestID  string         `json:"request_id,omitempty"`
	TraceID    string         `json:"trace_id,omitempty"`
}

// ring keeps the most recent entries; ids grow monotonically so a poller can ask
// for what is new.
type ring[T any] struct {
	mu    sync.Mutex
	items []T
	next  int
	full  bool
	seq   atomic.Int64
	setID func(*T, int64)
	getID func(T) int64
}

func newRing[T any](n int, set func(*T, int64), get func(T) int64) *ring[T] {
	return &ring[T]{items: make([]T, n), setID: set, getID: get}
}

func (r *ring[T]) add(v T) {
	r.setID(&v, r.seq.Add(1))
	r.mu.Lock()
	r.items[r.next] = v
	r.next = (r.next + 1) % len(r.items)
	if r.next == 0 {
		r.full = true
	}
	r.mu.Unlock()
}

// since returns entries with an id above after, newest first.
func (r *ring[T]) since(after int64) []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.next
	if r.full {
		n = len(r.items)
	}
	out := make([]T, 0, n)
	for i := 1; i <= n; i++ {
		v := r.items[(r.next-i+len(r.items))%len(r.items)]
		if r.getID(v) <= after {
			break
		}
		out = append(out, v)
	}
	return out
}

type devTools struct {
	requests *ring[RequestEntry]
	queries  *ring[SpanEntry]
	calls    *ring[SpanEntry]
	stop     func()
}

func newDevTools() *devTools {
	span := func() *ring[SpanEntry] {
		return newRing(devRing, func(e *SpanEntry, id int64) { e.ID = id }, func(e SpanEntry) int64 { return e.ID })
	}
	d := &devTools{
		requests: newRing(devRing, func(e *RequestEntry, id int64) { e.ID = id }, func(e RequestEntry) int64 { return e.ID }),
		queries:  span(),
		calls:    span(),
	}
	d.stop = graft.ObserveSpans(d.observe)
	return d
}

var spanKinds = map[graft.SpanKind]string{graft.SpanInternal: "internal", graft.SpanServer: "server",
	graft.SpanClient: "client", graft.SpanProducer: "producer", graft.SpanConsumer: "consumer"}

func (d *devTools) observe(r graft.SpanRecord) {
	if r.Kind == graft.SpanServer {
		// HTTP requests are recorded by the middleware; calls over other protocols
		// (gRPC) only exist as spans, so they are listed from here.
		if sys, _ := r.Attrs["rpc.system"].(string); sys != "" {
			svc, _ := r.Attrs["rpc.service"].(string)
			method, _ := r.Attrs["rpc.method"].(string)
			code, _ := r.Attrs["rpc.grpc.status_code"].(int)
			d.requests.add(RequestEntry{Time: r.Start, Method: protocolLabel(sys), Path: "/" + svc + "/" + method, Route: "/" + svc + "/" + method,
				Status: httpStatusOfGRPC(code), DurationMs: float64(r.Duration.Microseconds()) / 1000, RequestID: r.RequestID, TraceID: r.TraceID})
		}
		return
	}
	e := SpanEntry{Time: r.Start, Name: r.Name, Kind: spanKinds[r.Kind], DurationMs: float64(r.Duration.Microseconds()) / 1000,
		RequestID: r.RequestID, TraceID: r.TraceID}
	if r.Err != nil {
		e.Error = r.Err.Error()
	}
	if len(r.Attrs) > 0 {
		e.Attrs = make(map[string]any, len(r.Attrs))
		for k, v := range r.Attrs {
			if s, ok := v.(string); ok && len(s) > 300 {
				v = s[:300] + "..."
			}
			e.Attrs[k] = v
		}
	}
	if _, isDB := r.Attrs["db.system"]; isDB {
		if q, ok := r.Attrs["db.query.text"].(string); ok {
			e.Query = q
		}
		d.queries.add(e)
		return
	}
	d.calls.add(e)
}

func protocolLabel(sys string) string {
	if sys == "grpc" {
		return "gRPC"
	}
	return strings.ToUpper(sys)
}

// httpStatusOfGRPC is the conventional HTTP status of a gRPC status code, so
// the dev UI colours a failed call like a failed request.
func httpStatusOfGRPC(code int) int {
	switch code {
	case 0:
		return 200
	case 1:
		return 499
	case 3, 11:
		return 400
	case 4:
		return 504
	case 5:
		return 404
	case 6, 10:
		return 409
	case 7:
		return 403
	case 8:
		return 429
	case 9:
		return 422
	case 12:
		return 501
	case 14:
		return 503
	case 16:
		return 401
	}
	return 500
}

// middleware records every request except the dev tools' own and the probes.
func (d *devTools) middleware() web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if strings.HasPrefix(p, "/_graft") || p == "/healthz" || p == "/readyz" || p == "/startupz" || p == "/metrics" {
				next.ServeHTTP(w, r)
				return
			}
			start := time.Now()
			rec := &devRecorder{ResponseWriter: w, status: http.StatusOK}
			finished := false
			defer func() {
				status := rec.status
				if !finished {
					status = http.StatusInternalServerError // a handler panicked; Recover turns it into a 500
				}
				route := "unmatched"
				pat := rec.route
				if pat == "" {
					pat = r.Pattern
				}
				if pat != "" && pat != "/" {
					route = pat
					if _, rest, ok := strings.Cut(pat, " "); ok {
						route = rest
					}
				}
				d.requests.add(RequestEntry{Time: start, Method: r.Method, Path: r.URL.RequestURI(), Route: route, Status: status,
					DurationMs: float64(time.Since(start).Microseconds()) / 1000, Bytes: rec.bytes,
					RequestID: graft.RequestID(r.Context()), TraceID: graft.TraceID(r.Context()), Remote: r.RemoteAddr})
			}()
			next.ServeHTTP(rec, r)
			finished = true
		})
	}
}

type devRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
	route  string // recorded by the router (web.RouteRecorder)
}

// RecordRoute implements web.RouteRecorder.
func (w *devRecorder) RecordRoute(pattern string) { w.route = pattern }

func (w *devRecorder) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *devRecorder) Write(b []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *devRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *devRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ---- UI

type afterReq struct{ After web.Query[int64] }

func (r *afterReq) Fields() []web.Decl {
	return []web.Decl{web.QueryParam(&r.After).Default(0).Min(0).Doc("Only entries with an id above this")}
}

type uiResponse struct{ name string }

func (u uiResponse) Respond(w http.ResponseWriter, r *http.Request) error {
	b, err := fs.ReadFile(devUI, path.Join("devui", u.name))
	if err != nil {
		return errs.NotFound("NOT_FOUND", "no such dev UI asset")
	}
	ct := "text/html; charset=utf-8"
	switch path.Ext(u.name) {
	case ".js":
		ct = "text/javascript; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b) // a failed write means the client is gone
	return nil
}

type redirectToUI struct{}

func (redirectToUI) Respond(w http.ResponseWriter, r *http.Request) error {
	return web.Found("/_graft/").Respond(w, r)
}

type uiAssetReq struct{ Name web.Path[string] }

// mountDevTools adds the dev UI and its data endpoints.
func (m *Management) mountDevTools(r *web.Router, mw []web.Middleware) {
	d := m.dev
	hidden := func(name string) web.Endpoint[web.Empty, uiResponse] {
		return web.Endpoint[web.Empty, uiResponse]{Name: name, Hidden: true}
	}
	// The page itself is static and holds no data; its requests carry the token.
	index := hidden("actuator.devui")
	index.Run = func(context.Context, web.Empty) (uiResponse, error) { return uiResponse{"index.html"}, nil }
	web.Get(r, "/_graft/{$}", index)
	web.Get(r, "/_graft", web.Endpoint[web.Empty, redirectToUI]{
		Name: "actuator.devui_redirect", Hidden: true,
		Run: func(context.Context, web.Empty) (redirectToUI, error) { return redirectToUI{}, nil },
	})
	web.Get(r, "/_graft/ui/{name}", web.Endpoint[uiAssetReq, uiResponse]{
		Name: "actuator.devui_asset", Hidden: true,
		Run: func(_ context.Context, in uiAssetReq) (uiResponse, error) { return uiResponse{in.Name.Value}, nil },
	})

	web.Get(r, "/_graft/requests", web.Endpoint[afterReq, []RequestEntry]{
		Name: "actuator.requests", Hidden: true, Middleware: mw,
		Run: func(_ context.Context, in afterReq) ([]RequestEntry, error) {
			return d.requests.since(in.After.Value), nil
		},
	})
	web.Get(r, "/_graft/queries", web.Endpoint[afterReq, []SpanEntry]{
		Name: "actuator.queries", Hidden: true, Middleware: mw,
		Run: func(_ context.Context, in afterReq) ([]SpanEntry, error) { return d.queries.since(in.After.Value), nil },
	})
	web.Get(r, "/_graft/calls", web.Endpoint[afterReq, []SpanEntry]{
		Name: "actuator.calls", Hidden: true, Middleware: mw,
		Run: func(_ context.Context, in afterReq) ([]SpanEntry, error) { return d.calls.since(in.After.Value), nil },
	})
	m.log.Info("dev UI available", "url", fmt.Sprintf("/_graft/ (on the %s server)", map[bool]string{true: "management", false: "main"}[m.server != nil]))
}
