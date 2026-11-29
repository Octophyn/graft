package actuator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// addWork registers a route that runs a SQL-like span, a failing outbound call
// and returns, so the dev tools have something to show.
func addWork(r *web.Router) {
	web.Get(r, "/work", web.Endpoint[web.Empty, map[string]string]{
		Name: "work", Run: func(ctx context.Context, _ web.Empty) (map[string]string, error) {
			_, q := graft.StartSpan(ctx, graft.SpanClient, "SELECT",
				graft.StringAttr("db.system", "sqlite"), graft.StringAttr("db.query.text", "SELECT * FROM users WHERE id = 1"))
			q.End(nil)
			_, c := graft.StartSpan(ctx, graft.SpanClient, "GET upstream", graft.StringAttr("http.request.method", "GET"))
			c.End(errors.New("connection refused"))
			return map[string]string{"ok": "yes"}, nil
		}})
	web.Get(r, "/boom", web.Endpoint[web.Empty, map[string]string]{
		Name: "boom", Run: func(context.Context, web.Empty) (map[string]string, error) { return nil, errors.New("kaboom") }})
}

func devApp(t *testing.T, cfg map[string]any, profile string) string {
	t.Helper()
	m := map[string]any{"server": map[string]any{"port": 0}}
	for k, v := range cfg {
		m[k] = v
	}
	app := newApp(t, m, profile, graft.NewModule("t", graft.Invoke(addWork)))
	start(t, app)
	return serverURL(t, app)
}

func TestDevToolsAreOffUnlessStartedByGraftDev(t *testing.T) {
	t.Setenv(graft.EnvDev, "")
	base := devApp(t, nil, "dev")
	get(t, base, "/work")
	if code, _, _ := get(t, base, "/_graft/requests"); code != 404 {
		t.Fatalf("no dev endpoints in a normal run: %d", code)
	}
	if code, _, _ := get(t, base, "/_graft/"); code != 404 {
		t.Fatalf("no dev UI in a normal run: %d", code)
	}
	if graft.TracingEnabled() {
		t.Fatal("no span observer must be left behind")
	}
}

func TestDevToolsRecordRequestsQueriesAndCalls(t *testing.T) {
	t.Setenv(graft.EnvDev, "1")
	base := devApp(t, nil, "dev")
	_, _, hdr := get(t, base, "/work?x=1")
	rid := hdr.Get("X-Request-ID")
	get(t, base, "/boom")
	get(t, base, "/nope")
	get(t, base, "/healthz") // probes and the tools themselves are not listed
	get(t, base, "/_graft/info")

	var reqs []RequestEntry
	_, body, _ := get(t, base, "/_graft/requests")
	if err := json.Unmarshal(dataOf(body), &reqs); err != nil {
		t.Fatal(err, body)
	}
	if len(reqs) != 3 {
		t.Fatalf("three application requests, newest first: %+v", reqs)
	}
	if reqs[0].Path != "/nope" || reqs[0].Status != 404 || reqs[0].Route != "unmatched" {
		t.Fatalf("%+v", reqs[0])
	}
	if reqs[1].Path != "/boom" || reqs[1].Status != 500 || reqs[1].Route != "/boom" {
		t.Fatalf("%+v", reqs[1])
	}
	w := reqs[2]
	if w.Path != "/work?x=1" || w.Route != "/work" || w.Method != "GET" || w.Status != 200 || w.Bytes == 0 || w.DurationMs <= 0 || w.RequestID == "" {
		t.Fatalf("%+v", w)
	}
	if rid != "" && w.RequestID != rid {
		t.Fatalf("the entry carries the request id the client saw: %q vs %q", w.RequestID, rid)
	}

	var queries []SpanEntry
	_, body, _ = get(t, base, "/_graft/queries")
	_ = json.Unmarshal(dataOf(body), &queries)
	if len(queries) != 1 || queries[0].Query != "SELECT * FROM users WHERE id = 1" || queries[0].RequestID != w.RequestID || queries[0].Kind != "client" {
		t.Fatalf("SQL is attributed to its request: %+v", queries)
	}
	var calls []SpanEntry
	_, body, _ = get(t, base, "/_graft/calls")
	_ = json.Unmarshal(dataOf(body), &calls)
	if len(calls) != 1 || calls[0].Name != "GET upstream" || !strings.Contains(calls[0].Error, "connection refused") || calls[0].RequestID != w.RequestID {
		t.Fatalf("%+v", calls)
	}

	// Polling: only what is new.
	get(t, base, "/work")
	_, body, _ = get(t, base, "/_graft/requests?after="+itoa(reqs[0].ID))
	var fresh []RequestEntry
	_ = json.Unmarshal(dataOf(body), &fresh)
	if len(fresh) != 1 || fresh[0].Path != "/work" {
		t.Fatalf("after=<last id> returns only newer entries: %+v", fresh)
	}
	_, body, _ = get(t, base, "/_graft/requests?after="+itoa(fresh[0].ID))
	if string(dataOf(body)) != "[]" {
		t.Fatalf("nothing new is an empty list: %s", body)
	}
	if code, _, _ := get(t, base, "/_graft/requests?after=-1"); code != 422 {
		t.Fatalf("after is validated: %d", code)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestDevUIIsServed(t *testing.T) {
	t.Setenv(graft.EnvDev, "1")
	base := devApp(t, nil, "dev")
	code, body, hdr := get(t, base, "/_graft/")
	if code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/html") || !strings.Contains(body, "Graft") || !strings.Contains(body, "/_graft/ui/app.js") {
		t.Fatalf("%d %s %.80s", code, hdr.Get("Content-Type"), body)
	}
	if code, body, hdr := get(t, base, "/_graft/ui/app.js"); code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/javascript") || !strings.Contains(body, "graft-token") {
		t.Fatalf("%d %s", code, hdr.Get("Content-Type"))
	}
	if code, _, hdr := get(t, base, "/_graft/ui/style.css"); code != 200 || !strings.HasPrefix(hdr.Get("Content-Type"), "text/css") {
		t.Fatalf("%d", code)
	}
	if code, _, _ := get(t, base, "/_graft/ui/missing.js"); code != 404 {
		t.Fatalf("%d", code)
	}
	if code, _, _ := get(t, base, "/_graft/nothing"); code != 404 {
		t.Fatalf("an unknown /_graft path must not fall through to the UI: %d", code)
	}
	req, _ := http.NewRequest("GET", base+"/_graft", nil)
	res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 302 || res.Header.Get("Location") != "/_graft/" {
		t.Fatalf("/_graft redirects to the UI: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	// The dev endpoints stay out of the application's API docs.
	_, api, _ := get(t, base, "/_graft/docs/api.json")
	if strings.Contains(api, "actuator.") || strings.Contains(api, "_graft/requests") {
		t.Fatal("dev tools must be hidden from the API descriptor")
	}
}

func TestDevToolsRespectTheToken(t *testing.T) {
	t.Setenv(graft.EnvDev, "1")
	base := devApp(t, map[string]any{"actuator": map[string]any{"token": "0123456789abcdef-token"}}, "dev")
	if code, _, _ := get(t, base, "/_graft/requests"); code != 401 {
		t.Fatalf("the data needs the token: %d", code)
	}
	if code, _, _ := get(t, base, "/_graft/requests", "Authorization", "Bearer 0123456789abcdef-token"); code != 200 {
		t.Fatalf("%d", code)
	}
	if code, _, _ := get(t, base, "/_graft/"); code != 200 {
		t.Fatal("the static page holds no data and loads without it (the page sends the token itself)")
	}
}

func TestDevToolsAreRefusedInProd(t *testing.T) {
	t.Setenv(graft.EnvDev, "1")
	// auto: silently off in prod, even under GRAFT_DEV
	base := devApp(t, map[string]any{"actuator": map[string]any{"token": "0123456789abcdef-token"}}, "prod")
	if code, _, _ := get(t, base, "/_graft/requests", "Authorization", "Bearer 0123456789abcdef-token"); code != 404 {
		t.Fatalf("%d", code)
	}
	// "on": a configuration mistake worth failing for
	_, err := graft.New(graft.WithLogger(quiet), graft.Profile("prod"),
		graftConfig(map[string]any{"actuator": map[string]any{"devtools": "on"}}), web.Module(), Module())
	if err == nil || !strings.Contains(err.Error(), "devtools") {
		t.Fatalf("%v", err)
	}
	// explicit "off" wins under graft dev
	base = devApp(t, map[string]any{"actuator": map[string]any{"devtools": "off"}}, "dev")
	if code, _, _ := get(t, base, "/_graft/requests"); code != 404 {
		t.Fatalf("%d", code)
	}
}

func TestRingKeepsTheNewestEntries(t *testing.T) {
	r := newRing(3, func(e *RequestEntry, id int64) { e.ID = id }, func(e RequestEntry) int64 { return e.ID })
	for i := 1; i <= 5; i++ {
		r.add(RequestEntry{Path: itoa(int64(i))})
	}
	got := r.since(0)
	if len(got) != 3 || got[0].Path != "5" || got[2].Path != "3" || got[0].ID != 5 {
		t.Fatalf("%+v", got)
	}
	if n := len(r.since(4)); n != 1 {
		t.Fatalf("%d", n)
	}
	if n := len(newRing(3, func(e *RequestEntry, id int64) { e.ID = id }, func(e RequestEntry) int64 { return e.ID }).since(0)); n != 0 {
		t.Fatal("empty ring")
	}
}

func graftConfig(m map[string]any) graft.Option { return graft.WithConfig(configFromMap(m)) }

func TestDevToolsListGRPCCallsNextToRequests(t *testing.T) {
	t.Setenv(graft.EnvDev, "1")
	base := devApp(t, nil, "dev")
	ctx := graft.WithRequestID(context.Background(), "rpc-req-1")
	_, srv := graft.StartSpan(ctx, graft.SpanServer, "demo.v1.Users/Get",
		graft.StringAttr("rpc.system", "grpc"), graft.StringAttr("rpc.service", "demo.v1.Users"), graft.StringAttr("rpc.method", "Get"))
	srv.SetAttrs(graft.IntAttr("rpc.grpc.status_code", 5))
	srv.End(nil)

	var reqs []RequestEntry
	_, body, _ := get(t, base, "/_graft/requests")
	_ = json.Unmarshal(dataOf(body), &reqs)
	if len(reqs) != 1 {
		t.Fatalf("%s", body)
	}
	r := reqs[0]
	if r.Method != "gRPC" || r.Path != "/demo.v1.Users/Get" || r.Status != 404 || r.RequestID != "rpc-req-1" {
		t.Fatalf("a NotFound RPC reads like a 404: %+v", r)
	}
}
