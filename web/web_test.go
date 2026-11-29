package web

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// text is a plain-text response (Responder).
type text string

func (t text) Respond(w http.ResponseWriter, _ *http.Request) error {
	_, err := io.WriteString(w, string(t))
	return err
}

type helloReq struct{ Name Path[string] }

type echoBody struct {
	Msg string `json:"msg"`
}
type echoReq struct{ Body Body[echoBody] }

type noReq = Empty

func testRouter() *Router {
	r := defaultRouter(Config{MaxBodyBytes: 40, AccessLog: true}, quietLog)
	Get(r, "/hello/{name}", Endpoint[helloReq, text]{
		Run: func(_ context.Context, in helloReq) (text, error) { return text("hi " + in.Name.Value), nil },
	})
	Get(r, "/boom", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) { panic("kaboom") }})
	Get(r, "/err", Endpoint[Empty, Empty]{Run: func(context.Context, Empty) (Empty, error) {
		return Empty{}, errs.NotFound("USER_NOT_FOUND", "no such user").With("id", 7)
	}})
	Post(r, "/echo", Endpoint[echoReq, echoBody]{
		Run: func(_ context.Context, in echoReq) (echoBody, error) { return in.Body.Value, nil },
	})
	api := r.Group("/api/v1", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Group", "yes")
			next.ServeHTTP(w, req)
		})
	})
	Get(api, "/ping", Endpoint[Empty, text]{Run: func(context.Context, Empty) (text, error) { return "pong", nil }})
	return r
}

func do(r http.Handler, method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// failure is a decoded failure envelope. Details is data seen the way errs
// stores it: the violations list under "violations", or the details object.
type failure struct {
	Envelope[any]
	Details map[string]any
}

func problem(t *testing.T, w *httptest.ResponseRecorder) failure {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type %q body %s", ct, w.Body)
	}
	var p failure
	if err := json.Unmarshal(w.Body.Bytes(), &p.Envelope); err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusFailure || w.Code < 400 {
		t.Fatalf("not a failure envelope: %d %s", w.Code, w.Body)
	}
	switch d := p.Data.(type) {
	case []any:
		p.Details = map[string]any{"violations": d}
	case map[string]any:
		p.Details = d
	}
	return p
}

// dataOf returns the raw data of an envelope (nil when body is not one).
func dataOf(body []byte) []byte {
	var env Envelope[json.RawMessage]
	_ = json.Unmarshal(body, &env)
	return env.Data
}

// data decodes the data of a success envelope into v.
func data(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	env := Envelope[json.RawMessage]{}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("not an envelope: %v %s", err, w.Body)
	}
	if env.Status != StatusSuccess || env.Code != CodeOK {
		t.Fatalf("not a success envelope: %s", w.Body)
	}
	if err := json.Unmarshal(env.Data, v); err != nil {
		t.Fatalf("data: %v %s", err, w.Body)
	}
}

func TestRoutingGroupsAndHeaders(t *testing.T) {
	r := testRouter()
	if w := do(r, "GET", "/hello/ada", ""); w.Body.String() != "hi ada" || w.Header().Get("X-Request-ID") == "" ||
		w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("%d %q %v", w.Code, w.Body, w.Header())
	}
	if w := do(r, "GET", "/api/v1/ping", ""); w.Body.String() != "pong" || w.Header().Get("X-Group") != "yes" {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	if w := do(r, "GET", "/hello/ada", "", "X-Request-ID", "abc-123"); w.Header().Get("X-Request-ID") != "abc-123" {
		t.Fatal("should keep valid incoming id")
	}
	if w := do(r, "GET", "/hello/ada", "", "X-Request-ID", "bad id\n<x>"); strings.ContainsAny(w.Header().Get("X-Request-ID"), " <>\n") {
		t.Fatal("must replace unsafe id")
	}
	if len(r.Routes()) != 5 {
		t.Fatalf("%+v", r.Routes())
	}
}

func TestNotFoundAndMethodNotAllowed(t *testing.T) {
	r := testRouter()
	w := do(r, "GET", "/nope", "")
	if p := problem(t, w); w.Code != 404 || p.Code != "ROUTE_NOT_FOUND" || p.RequestID == "" {
		t.Fatalf("%d %+v", w.Code, p)
	}
	w = do(r, "POST", "/hello/ada", "")
	if p := problem(t, w); w.Code != 405 || p.Code != "METHOD_NOT_ALLOWED" || w.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("%d %+v allow=%q", w.Code, p, w.Header().Get("Allow"))
	}
}

func TestPanicAndErrorMapping(t *testing.T) {
	r := testRouter()
	w := do(r, "GET", "/boom", "")
	if p := problem(t, w); w.Code != 500 || p.Code != "INTERNAL" || strings.Contains(w.Body.String(), "kaboom") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = do(r, "GET", "/err", "")
	if p := problem(t, w); w.Code != 404 || p.Code != "USER_NOT_FOUND" || p.Details["id"] != float64(7) {
		t.Fatalf("%d %+v", w.Code, p)
	}
}

func TestBodyLimit(t *testing.T) {
	r := testRouter()
	if w := do(r, "POST", "/echo", `{"msg":"short"}`, "Content-Type", "application/json"); w.Code != 200 || !strings.Contains(w.Body.String(), "short") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w := do(r, "POST", "/echo", `{"msg":"`+strings.Repeat("x", 100)+`"}`, "Content-Type", "application/json")
	if p := problem(t, w); w.Code != 413 || p.Code != "PAYLOAD_TOO_LARGE" {
		t.Fatalf("%d %+v", w.Code, p)
	}
}

func TestModuleEndToEnd(t *testing.T) {
	cfg := config.FromMap(map[string]any{"server": map[string]any{"port": 0, "shutdown_delay": "0s"}})
	var srv *Server
	app, err := graft.New(graft.WithLogger(quietLog), graft.WithConfig(cfg), Module(),
		graft.NewModule("t", graft.Invoke(func(r *Router, s *Server) {
			srv = s
			Get(r, "/ping", Endpoint[Empty, text]{Run: func(context.Context, Empty) (text, error) { return "pong", nil }})
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + srv.Addr() + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "pong" {
		t.Fatalf("%s", b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2e9)
	defer cancel()
	if err := app.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := http.Get("http://" + srv.Addr() + "/ping"); err == nil {
		t.Fatal("server should be closed")
	}
}

func TestInvalidConfigFailsStartup(t *testing.T) {
	cfg := config.FromMap(map[string]any{"server": map[string]any{"port": 70000}})
	if _, err := graft.New(graft.WithLogger(quietLog), graft.WithConfig(cfg), Module()); err == nil ||
		!strings.Contains(err.Error(), "server.port") {
		t.Fatalf("got %v", err)
	}
}

func TestPortInUseFailsStart(t *testing.T) {
	cfg := config.FromMap(map[string]any{"server": map[string]any{"port": 0}})
	var first *Server
	a1, _ := graft.New(graft.WithLogger(quietLog), graft.WithConfig(cfg), Module(),
		graft.NewModule("t", graft.Invoke(func(s *Server) { first = s })))
	if err := a1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer a1.Stop(context.Background())
	_, port, _ := strings.Cut(first.Addr(), "]:")
	if port == first.Addr() {
		_, port, _ = strings.Cut(first.Addr(), ":")
	}
	cfg2 := config.FromMap(map[string]any{"server": map[string]any{"port": port}})
	a2, err := graft.New(graft.WithLogger(quietLog), graft.WithConfig(cfg2), Module())
	if err != nil {
		t.Fatal(err)
	}
	if err := a2.Start(context.Background()); err == nil {
		t.Fatal("want bind error")
	}
}
