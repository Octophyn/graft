package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const mockAPI = `{
 "app": {"name": "shop"},
 "endpoints": [
  {"name": "users.get", "method": "GET", "path": "/api/v1/users/{id}",
   "params": [{"name": "id", "in": "path", "type": "int"}],
   "responses": [{"status": 200, "type": "User", "kind": "success"}],
   "errors": ["USER_NOT_FOUND", "INTERNAL"]},
  {"name": "users.create", "method": "POST", "path": "/api/v1/users", "body": {"type": "NewUser"},
   "responses": [{"status": 201, "type": "User", "kind": "success"}], "errors": ["EMAIL_TAKEN"]},
  {"name": "orders.list", "method": "GET", "path": "/api/v1/orders",
   "responses": [{"status": 200, "type": "OffsetPage<Order>", "kind": "success"}]},
  {"name": "users.delete", "method": "DELETE", "path": "/api/v1/users/{id}",
   "params": [{"name": "id", "in": "path", "type": "int"}],
   "responses": [{"status": 200, "kind": "success"}]},
  {"name": "export", "method": "GET", "path": "/export.csv",
   "responses": [{"status": 200, "type": "string", "kind": "success", "content_type": "text/csv"}]},
  {"name": "events", "method": "GET", "path": "/events", "stream": {"kind": "sse"},
   "responses": [{"status": 200, "kind": "success", "content_type": "text/event-stream"}]}
 ],
 "types": {
  "User": {"fields": [
   {"name": "id", "type": "int", "example": "1"},
   {"name": "name", "type": "string", "example": "Ada Lovelace"},
   {"name": "role", "type": "string", "enum": ["admin", "member"]},
   {"name": "tags", "type": "[]string"},
   {"name": "created_at", "type": "time"},
   {"name": "manager", "type": "User", "nullable": true}]},
  "Order": {"fields": [{"name": "id", "type": "int"}, {"name": "lines", "type": "map[string]int"}]},
  "OffsetPage<Order>": {"fields": [{"name": "items", "type": "[]Order"}, {"name": "total", "type": "int64"}]}
 },
 "errors": [
  {"code": "USER_NOT_FOUND", "status": 404, "message": "no such user"},
  {"code": "EMAIL_TAKEN", "status": 409, "message": "email already registered"},
  {"code": "INTERNAL", "status": 500, "message": "internal error"}
 ]
}`

func mockServer(t *testing.T, o mockOptions) (http.Handler, []string) {
	t.Helper()
	var d mockDescriptor
	if err := json.Unmarshal([]byte(mockAPI), &d); err != nil {
		t.Fatal(err)
	}
	return newMockHandler(d, o)
}

func mockDo(t *testing.T, h http.Handler, method, target, body string, hdr ...string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var env map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return w, env
}

func TestMockServesExamplesInTheEnvelope(t *testing.T) {
	h, skipped := mockServer(t, mockOptions{})
	if len(skipped) != 1 || !strings.Contains(skipped[0], "/events") {
		t.Fatalf("streams are reported, not mocked: %v", skipped)
	}
	w, env := mockDo(t, h, "GET", "/api/v1/users/42", "")
	if w.Code != 200 || env["status"] != "success" || env["code"] != "OK" || env["request_id"] == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	u := env["data"].(map[string]any)
	if u["id"] != float64(42) || u["name"] != "Ada Lovelace" || u["role"] != "admin" || u["created_at"] != "2026-01-01T12:00:00Z" {
		t.Fatalf("path value echoed, examples and enums used: %v", u)
	}
	if tags := u["tags"].([]any); len(tags) != 1 {
		t.Fatalf("a list has one item: %v", u["tags"])
	}
	if _, ok := u["manager"].(map[string]any); !ok {
		t.Fatalf("a recursive type stops, but nests: %v", u["manager"])
	}

	w, env = mockDo(t, h, "POST", "/api/v1/users", `{"name":"x"}`, "Content-Type", "application/json")
	if w.Code != 201 || env["data"] == nil {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w, env = mockDo(t, h, "POST", "/api/v1/users", `{not json`, "Content-Type", "application/json"); w.Code != 400 || env["code"] != "MALFORMED_JSON" {
		t.Fatalf("a malformed body: %d %s", w.Code, w.Body)
	}
	_, env = mockDo(t, h, "GET", "/api/v1/orders", "")
	page := env["data"].(map[string]any)
	if items := page["items"].([]any); len(items) != 1 || items[0].(map[string]any)["lines"].(map[string]any)["key"] != float64(1) {
		t.Fatalf("generic page with nested list and map: %v", page)
	}
	if w, env = mockDo(t, h, "DELETE", "/api/v1/users/1", ""); w.Code != 200 || env["data"] != nil {
		t.Fatalf("no body type: data null: %s", w.Body)
	}
	if w, _ = mockDo(t, h, "GET", "/export.csv", ""); w.Header().Get("Content-Type") != "text/csv" || !strings.HasPrefix(w.Body.String(), "id,name") {
		t.Fatalf("non-JSON responses: %q %q", w.Header().Get("Content-Type"), w.Body)
	}
	if w, _ = mockDo(t, h, "GET", "/nope", ""); w.Code != 404 {
		t.Fatalf("unknown path: %d", w.Code)
	}
	_, env = mockDo(t, h, "GET", "/__mock", "")
	if eps := env["data"].(map[string]any)["endpoints"].([]any); len(eps) != 5 {
		t.Fatalf("index: %v", eps)
	}
}

func TestMockDeclaredErrorsFaultsAndLatency(t *testing.T) {
	h, _ := mockServer(t, mockOptions{})
	w, env := mockDo(t, h, "GET", "/api/v1/users/1", "", "X-Mock-Error", "USER_NOT_FOUND")
	if w.Code != 404 || env["status"] != "failure" || env["code"] != "USER_NOT_FOUND" || env["msg"] != "no such user" {
		t.Fatalf("a declared error: %d %s", w.Code, w.Body)
	}
	if w, env = mockDo(t, h, "GET", "/api/v1/users/1", "", "X-Mock-Error", "EMAIL_TAKEN"); w.Code != 400 || env["code"] != "MOCK_UNKNOWN_ERROR" {
		t.Fatalf("an error the endpoint does not declare: %d %s", w.Code, w.Body)
	}

	faulty, _ := mockServer(t, mockOptions{faultRate: 1})
	if w, env = mockDo(t, faulty, "GET", "/api/v1/users/1", ""); w.Code != 503 || env["code"] != "UNAVAILABLE" {
		t.Fatalf("fault rate 1: %d", w.Code)
	}
	slow, _ := mockServer(t, mockOptions{minDelay: 30 * time.Millisecond, maxDelay: 60 * time.Millisecond})
	start := time.Now()
	var wg sync.WaitGroup
	for range 8 { // concurrent requests share the random source safely
		wg.Go(func() { mockDo(t, slow, "GET", "/api/v1/users/1", "") })
	}
	wg.Wait()
	if time.Since(start) < 30*time.Millisecond {
		t.Fatal("latency was not applied")
	}

	cors, _ := mockServer(t, mockOptions{cors: true})
	w, _ = mockDo(t, cors, "OPTIONS", "/api/v1/users/1", "", "Origin", "http://localhost:5173", "Access-Control-Request-Headers", "content-type")
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
		t.Fatalf("preflight: %d %v", w.Code, w.Header())
	}
}

func TestParseLatency(t *testing.T) {
	for in, want := range map[string][2]time.Duration{"": {0, 0}, "50ms": {50 * time.Millisecond, 50 * time.Millisecond}, "10ms-1s": {10 * time.Millisecond, time.Second}} {
		a, b, err := parseLatency(in)
		if err != nil || a != want[0] || b != want[1] {
			t.Errorf("%q: %v %v %v", in, a, b, err)
		}
	}
	for _, bad := range []string{"fast", "1s-10ms", "-5ms"} {
		if _, _, err := parseLatency(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

// The whole command against a real application's description: every
// endpoint of the e2e-like minimal app is served.
func TestMockCommandBuildsFromAnApp(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an application")
	}
	arts, err := docArtifacts("../../bench/minimal", "dev")
	if err != nil {
		t.Fatal(err)
	}
	var d mockDescriptor
	if err := json.Unmarshal(arts["graft.api.json"], &d); err != nil {
		t.Fatal(err)
	}
	h, _ := newMockHandler(d, mockOptions{})
	if w, env := mockDo(t, h, "GET", "/hello", ""); w.Code != 200 || env["status"] != "success" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if err := cmdMock([]string{"--latency", "slow"}); err == nil {
		t.Fatal("bad flags are refused")
	}
}
