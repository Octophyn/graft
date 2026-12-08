package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const mockUsage = `graft mock [pkg] [--descriptor graft.api.json] [--addr 127.0.0.1:8081]
           [--latency 50ms | 50ms-300ms] [--fault-rate 0.1] [--seed 1] [--cors] [--profile dev]
  Serve the application's API from its description alone, for front-end work
  before (or without) the backend: every endpoint answers with its success
  response, built from the response type's documented examples (a field named
  like a path parameter echoes it), in the same envelope as the real server.
  A request with "X-Mock-Error: CODE" gets that declared error instead (with
  its status). --latency delays every answer (a range picks at random);
  --fault-rate answers that share of requests 503 UNAVAILABLE, to exercise
  retries and error states. GET /__mock lists the endpoints. --cors allows any
  origin (development only). The API comes from the app in pkg (built, not
  started) or from a graft.api.json file.`

func cmdMock(args []string) error {
	cors := hasBool(args, "cors")
	pos, flags, err := parseArgs(stripBool(args, "cors"), "descriptor", "addr", "latency", "fault-rate", "seed", "profile")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", mockUsage)
	}
	opts := mockOptions{cors: cors}
	if opts.minDelay, opts.maxDelay, err = parseLatency(flags["latency"]); err != nil {
		return err
	}
	if v := flags["fault-rate"]; v != "" {
		if opts.faultRate, err = strconv.ParseFloat(v, 64); err != nil || opts.faultRate < 0 || opts.faultRate > 1 {
			return fmt.Errorf("--fault-rate is a fraction between 0 and 1")
		}
	}
	seed := uint64(time.Now().UnixNano())
	if v := flags["seed"]; v != "" {
		if seed, err = strconv.ParseUint(v, 10, 64); err != nil {
			return fmt.Errorf("--seed is a number")
		}
	}
	opts.rng = newLockedRand(seed)

	var raw []byte
	if f := flags["descriptor"]; f != "" {
		if len(pos) > 0 {
			return fmt.Errorf("give a package or --descriptor, not both")
		}
		if raw, err = os.ReadFile(f); err != nil {
			return err
		}
	} else {
		pkg := "."
		if len(pos) == 1 {
			pkg = pos[0]
		}
		arts, err := docArtifacts(pkg, docProfile(flags))
		if err != nil {
			return err
		}
		if raw = arts["graft.api.json"]; raw == nil {
			return fmt.Errorf("the application produced no API description (is web.Module installed?)")
		}
	}
	var d mockDescriptor
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("reading the API description: %w", err)
	}
	h, skipped := newMockHandler(d, opts)
	addr := valueOr(flags["addr"], "127.0.0.1:8081")
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	fmt.Printf("mock of %s: %d endpoints on http://%s (index: /__mock)\n", d.App.Name, len(d.Endpoints)-len(skipped), ln.Addr())
	for _, s := range skipped {
		fmt.Printf("  not mocked: %s\n", s)
	}
	if cors {
		fmt.Println("  CORS: any origin (development only)")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func parseLatency(s string) (time.Duration, time.Duration, error) {
	if s == "" {
		return 0, 0, nil
	}
	lo, hi, isRange := strings.Cut(s, "-")
	a, err := time.ParseDuration(lo)
	if err != nil || a < 0 {
		return 0, 0, fmt.Errorf("--latency wants a duration or a range, such as 50ms or 50ms-300ms")
	}
	b := a
	if isRange {
		if b, err = time.ParseDuration(hi); err != nil || b < a {
			return 0, 0, fmt.Errorf("--latency wants a duration or a range, such as 50ms or 50ms-300ms")
		}
	}
	return a, b, nil
}

// The part of graft.api.json the mock needs.
type mockDescriptor struct {
	App struct {
		Name string `json:"name"`
	} `json:"app"`
	Endpoints []mockEndpoint       `json:"endpoints"`
	Types     map[string]mockType  `json:"types"`
	Errors    []mockError          `json:"errors"`
	byCode    map[string]mockError // filled by newMockHandler
}

type mockEndpoint struct {
	Name      string          `json:"name"`
	Method    string          `json:"method"`
	Path      string          `json:"path"`
	Params    []mockField     `json:"params"`
	Body      json.RawMessage `json:"body"`
	Responses []struct {
		Status      int    `json:"status"`
		Type        string `json:"type"`
		Kind        string `json:"kind"`
		ContentType string `json:"content_type"`
	} `json:"responses"`
	Errors []string        `json:"errors"`
	Stream json.RawMessage `json:"stream"`
}

type mockType struct {
	Fields []mockField `json:"fields"`
}

type mockField struct {
	Name     string   `json:"name"`
	In       string   `json:"in"`
	Type     string   `json:"type"`
	Example  string   `json:"example"`
	Enum     []string `json:"enum"`
	Nullable bool     `json:"nullable"`
}

type mockError struct {
	Code    string `json:"code"`
	Status  int    `json:"status"`
	Message string `json:"message"`
}

type mockOptions struct {
	minDelay, maxDelay time.Duration
	faultRate          float64
	cors               bool
	rng                *lockedRand
}

// lockedRand is a rand.Rand safe for the concurrent requests.
type lockedRand struct {
	mu sync.Mutex
	r  *rand.Rand
}

func newLockedRand(seed uint64) *lockedRand {
	return &lockedRand{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

func (l *lockedRand) Float64() float64 { l.mu.Lock(); defer l.mu.Unlock(); return l.r.Float64() }

func (l *lockedRand) Int64N(n int64) int64 { l.mu.Lock(); defer l.mu.Unlock(); return l.r.Int64N(n) }

// newMockHandler serves every endpoint it can; it returns the ones it cannot
// (streams, or a path the router refuses).
func newMockHandler(d mockDescriptor, o mockOptions) (http.Handler, []string) {
	if o.rng == nil {
		o.rng = newLockedRand(1)
	}
	d.byCode = map[string]mockError{}
	for _, e := range d.Errors {
		d.byCode[e.Code] = e
	}
	mux := http.NewServeMux()
	var skipped []string
	var seq atomic.Uint64
	var index []string
	for _, ep := range d.Endpoints {
		ep := ep
		label := ep.Method + " " + ep.Path
		if len(ep.Stream) > 0 && string(ep.Stream) != "null" {
			skipped = append(skipped, label+" (a stream: SSE and WebSocket are not mocked)")
			continue
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rid := fmt.Sprintf("mock-%d", seq.Add(1))
			mockDelay(r.Context(), o)
			if code := r.Header.Get("X-Mock-Error"); code != "" {
				e, ok := d.byCode[code]
				if !ok || !contains(ep.Errors, code) {
					e = mockError{Code: "MOCK_UNKNOWN_ERROR", Status: http.StatusBadRequest,
						Message: fmt.Sprintf("%s does not declare the error %q (it declares %s)", label, code, strings.Join(ep.Errors, ", "))}
				}
				writeMockEnvelope(w, e.Status, "failure", e.Code, e.Message, rid, nil)
				return
			}
			if o.faultRate > 0 && o.rng.Float64() < o.faultRate {
				writeMockEnvelope(w, http.StatusServiceUnavailable, "failure", "UNAVAILABLE", "injected fault (graft mock --fault-rate)", rid, nil)
				return
			}
			if len(ep.Body) > 0 && string(ep.Body) != "null" && r.Body != nil && strings.Contains(r.Header.Get("Content-Type"), "json") {
				b, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
				if len(b) > 0 && !json.Valid(b) {
					writeMockEnvelope(w, http.StatusBadRequest, "failure", "MALFORMED_JSON", "the request body is not valid JSON", rid, nil)
					return
				}
			}
			status, typ, ctype := http.StatusOK, "", ""
			for _, resp := range ep.Responses {
				if resp.Kind == "success" {
					status, typ, ctype = resp.Status, resp.Type, resp.ContentType
					break
				}
			}
			if ctype != "" && ctype != "application/json" {
				w.Header().Set("Content-Type", ctype)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, mockText(ctype))
				return
			}
			var data any
			if typ != "" {
				data = d.sample(typ, pathValues(r, ep.Params), 0)
			}
			if status >= 300 && status < 400 {
				w.Header().Set("Location", "/")
			}
			writeMockEnvelope(w, status, "success", "OK", "", rid, data)
		})
		var handler http.Handler = h
		if o.cors {
			handler = mockCORS(h)
		}
		if err := safeHandle(mux, label, handler); err != nil {
			skipped = append(skipped, label+" ("+err.Error()+")")
			continue
		}
		index = append(index, label)
	}
	sort.Strings(index)
	mux.HandleFunc("GET /__mock", func(w http.ResponseWriter, r *http.Request) {
		writeMockEnvelope(w, http.StatusOK, "success", "OK", "", "mock-index", map[string]any{"app": d.App.Name, "endpoints": index, "not_mocked": skipped})
	})
	var root http.Handler = mux
	if o.cors {
		root = mockCORS(mux) // also answers preflights for paths with no OPTIONS endpoint
	}
	return root, skipped
}

func safeHandle(mux *http.ServeMux, pattern string, h http.Handler) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%v", p)
		}
	}()
	mux.Handle(pattern, h)
	return nil
}

func mockDelay(ctx context.Context, o mockOptions) {
	d := o.minDelay
	if o.maxDelay > o.minDelay {
		d += time.Duration(o.rng.Int64N(int64(o.maxDelay - o.minDelay)))
	}
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// mockCORS allows any origin: for a front end served from another port in
// development. DEVELOPMENT ONLY - NOT SECURE FOR PRODUCTION.
func mockCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeMockEnvelope(w http.ResponseWriter, httpStatus int, status, code, msg, rid string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Mock", "true")
	b, err := json.Marshal(map[string]any{"status": status, "msg": msg, "code": code, "request_id": rid, "trace_id": "", "data": data})
	if err != nil {
		httpStatus, b = http.StatusInternalServerError, []byte(`{"status":"failure","code":"INTERNAL","msg":"mock encoding failed"}`)
	}
	if httpStatus == http.StatusNoContent || httpStatus == http.StatusNotModified {
		w.WriteHeader(httpStatus)
		return
	}
	w.WriteHeader(httpStatus)
	_, _ = w.Write(b)
}

func mockText(ctype string) string {
	switch {
	case strings.Contains(ctype, "csv"):
		return "id,name\n1,example\n"
	case strings.Contains(ctype, "html"):
		return "<!doctype html><title>mock</title><p>mock response</p>\n"
	case strings.Contains(ctype, "xml"):
		return "<?xml version=\"1.0\"?><mock/>\n"
	default:
		return "mock response\n"
	}
}

// pathValues are the request's path parameters, so fields named like them
// echo what the client asked for.
func pathValues(r *http.Request, params []mockField) map[string]string {
	out := map[string]string{}
	for _, p := range params {
		if p.In == "path" {
			if v := r.PathValue(p.Name); v != "" {
				out[strings.ToLower(p.Name)] = v
			}
		}
	}
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// sample builds a value of the descriptor type typ.
func (d mockDescriptor) sample(typ string, path map[string]string, depth int) any {
	if depth > 6 {
		return nil
	}
	switch {
	case strings.HasPrefix(typ, "*"):
		return d.sample(typ[1:], path, depth)
	case strings.HasPrefix(typ, "[]"):
		if typ == "[]byte" {
			return "bW9jaw=="
		}
		return []any{d.sample(typ[2:], path, depth+1)}
	case strings.HasPrefix(typ, "map["):
		if end := matchingBracket(typ, 4); end > 0 { // after "map["
			return map[string]any{"key": d.sample(typ[end+1:], path, depth+1)}
		}
		return map[string]any{}
	}
	if v, ok := scalarSample(typ); ok {
		return v
	}
	t, ok := d.Types[typ]
	if !ok {
		return nil // a type the description does not detail
	}
	obj := make(map[string]any, len(t.Fields))
	for _, f := range t.Fields {
		obj[f.Name] = d.fieldSample(f, path, depth+1)
	}
	return obj
}

func (d mockDescriptor) fieldSample(f mockField, path map[string]string, depth int) any {
	if v, ok := path[strings.ToLower(f.Name)]; ok {
		if parsed, ok := parseScalar(f.Type, v); ok {
			return parsed
		}
	}
	if f.Example != "" {
		if parsed, ok := parseScalar(f.Type, f.Example); ok {
			return parsed
		}
		var anyv any
		if json.Unmarshal([]byte(f.Example), &anyv) == nil {
			return anyv
		}
	}
	if len(f.Enum) > 0 {
		if parsed, ok := parseScalar(f.Type, f.Enum[0]); ok {
			return parsed
		}
	}
	if f.Type == "string" {
		return "example " + f.Name
	}
	return d.sample(f.Type, path, depth)
}

func scalarSample(typ string) (any, bool) {
	switch typ {
	case "string":
		return "example", true
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64", "integer":
		return 1, true
	case "float32", "float64", "number":
		return 1.5, true
	case "bool", "boolean":
		return true, true
	case "time":
		return "2026-01-01T12:00:00Z", true
	case "duration":
		return "1s", true
	case "bytes":
		return "bW9jaw==", true
	case "any", "Empty", "NoContent":
		return nil, true
	}
	return nil, false
}

func parseScalar(typ, s string) (any, bool) {
	switch typ {
	case "string", "time", "duration":
		return s, true
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64":
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
	case "float32", "float64":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f, true
		}
	case "bool":
		if b, err := strconv.ParseBool(s); err == nil {
			return b, true
		}
	}
	return nil, false
}

// matchingBracket returns the index of the "]" closing the "[" at open-1.
func matchingBracket(s string, from int) int {
	depth := 1
	for i := from; i < len(s); i++ {
		switch s[i] {
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}
