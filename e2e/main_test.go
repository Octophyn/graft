package e2e

import (
	"context"
	"encoding/json"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/otel"
	"github.com/Octophyn/graft/web"
)

// startApp boots the real application (all sample modules) on a random port.
var spans = tracetest.NewInMemoryExporter()

// metricsOut captures what the OTLP metrics pipeline would send to a backend.
type metricsOut struct {
	mu   sync.Mutex
	last *metricdata.ResourceMetrics
}

func (m *metricsOut) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}
func (m *metricsOut) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}
func (m *metricsOut) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	m.mu.Lock()
	m.last = rm
	m.mu.Unlock()
	return nil
}
func (m *metricsOut) ForceFlush(context.Context) error { return nil }
func (m *metricsOut) Shutdown(context.Context) error   { return nil }

var exportedMetrics = &metricsOut{}

// upstreamStub plays another service: it fails its first call to /params/{id},
// records what it was sent, and answers like the real endpoint would.
var upstreamStub = struct {
	sync.Mutex
	calls   int
	headers []http.Header
}{}

func startApp(t *testing.T) (base string, app *graft.App) {
	t.Helper()
	return startAppIn(t, "config")
}

// startAppIn is startApp with the configuration files read from dir.
func startAppIn(t *testing.T, dir string) (base string, app *graft.App) {
	t.Helper()
	expectDatabasesClosed(t)
	// Capture every span in memory (synchronously) so the test can inspect traces.
	telemetryOptions = []otel.Option{otel.WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(spans)), otel.WithMetricExporter(exportedMetrics)}
	// Real config files (config/config.yaml) plus flags, as in production.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamStub.Lock()
		upstreamStub.calls++
		n := upstreamStub.calls
		upstreamStub.headers = append(upstreamStub.headers, r.Header.Clone())
		upstreamStub.Unlock()
		if n == 1 {
			http.Error(w, "warming up", http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/404") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","msg":"","code":"OK","request_id":"up-1","trace_id":"","data":{"id":7,"page":1,"kind":"b","tags":null,"since_set":false,"timeout":"5s","verbose":false,"trace":"","session":""}}`)
	}))
	t.Cleanup(stub.Close)
	cfg, err := config.Load(config.Options{Dir: dir, Profile: "test", EnvPrefix: "E2E",
		Args: []string{"--upstream.base_url=" + stub.URL, "--server.port=0", "--grpc.disabled=true", "--heartbeat.interval=1h", "--database.dsn=file:" + filepath.Join(t.TempDir(), "test.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"}})
	if err != nil {
		t.Fatal(err)
	}
	var srv *web.Server
	opts := append(appOptions(),
		graft.WithConfig(cfg),
		graft.Profile("test"), // the profile the configuration above was loaded for
		graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		graft.NewModule("test", graft.Invoke(func(s *web.Server) { srv = s })))
	app, err = graft.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := app.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	return "http://" + srv.Addr(), app
}

type resp struct {
	code int
	hdr  http.Header
	body string
}

// json decodes the body: for a success envelope, its data object; for a
// failure envelope (or JSON that is not an envelope, such as the OAuth token
// endpoint's answer), the whole document.
func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("not json (%d): %q", r.code, r.body)
	}
	if m["status"] == web.StatusSuccess {
		if d, ok := m["data"].(map[string]any); ok {
			return d
		}
	}
	return m
}

// data decodes the data of the response envelope into v.
func (r resp) data(t *testing.T, v any) {
	t.Helper()
	var env web.Envelope[json.RawMessage]
	if err := json.Unmarshal([]byte(r.body), &env); err != nil || env.Status == "" {
		t.Fatalf("not an envelope (%d): %q", r.code, r.body)
	}
	if err := json.Unmarshal(env.Data, v); err != nil {
		t.Fatalf("data (%d): %v %q", r.code, err, r.body)
	}
}

func call(t *testing.T, method, url, body string, hdr ...string) resp {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if strings.EqualFold(hdr[i], "Cookie") {
			req.Header.Add("Cookie", hdr[i+1])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, string(b)}
}

func want(t *testing.T, r resp, code int, contains ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("status %d, want %d: %s", r.code, code, r.body)
	}
	for _, c := range contains {
		if !strings.Contains(r.body, c) {
			t.Fatalf("body missing %q: %s", c, r.body)
		}
	}
}

func TestSamples(t *testing.T) {
	base, app := startApp(t)
	api := base + "/api/v1"
	adminAuth := login(t, api, "ada", "lovelace") // PBKDF2 at 600k iterations: log in once, reuse

	t.Run("lifecycle and DI", func(t *testing.T) {
		if !app.Ready() {
			t.Fatal("app should be ready")
		}
		r := call(t, "GET", api+"/samples/di", "")
		want(t, r, 200, `"state":"ready"`, "*e2e.Greeter", "e2e.Clock")
		want(t, call(t, "GET", base+"/hello/ada", ""), 200, "hello ada")
	})

	t.Run("config provenance and secrets", func(t *testing.T) {
		r := call(t, "GET", api+"/samples/config", "")
		want(t, r, 200, `"key":"features.max_items","value":"25","source":"config.yaml"`, // from the YAML file
			`"key":"server.port","value":"0","source":"flag"`, // flag beat the file
			`"key":"features.greeting_style"`, `"source":"default"`)
		if strings.Contains(r.body, "mode=memory") {
			t.Fatal("the database DSN is a secret and must be masked")
		}
		want(t, r, 200, `"key":"database.driver","value":"sqlite"`)
		if strings.Contains(r.body, "not-a-real-key") {
			t.Fatal("secret leaked")
		}
		want(t, r, 200, "******")
	})

	t.Run("params of every kind", func(t *testing.T) {
		r := call(t, "GET", api+"/samples/params/7?tags=a,b&since=2026-01-02T03:04:05Z&timeout=1500ms&verbose=true&kind=b",
			"", "X-Trace-Id", "tr-1", "Cookie", "session=s1")
		want(t, r, 200, `"id":7`, `"page":1`, `"tags":["a","b"]`, `"since":"2026-01-02T03:04:05Z"`,
			`"timeout":"1.5s"`, `"verbose":true`, `"trace":"tr-1"`, `"session":"s1"`, `"kind":"b"`)
		want(t, call(t, "GET", api+"/samples/params/7?tags=x&tags=y", ""), 200, `"tags":["x","y"]`)
		want(t, call(t, "GET", api+"/samples/params/abc?page=0", ""), 400, "INVALID_PARAMETER")
		want(t, call(t, "GET", api+"/samples/params/7?kind=z", ""), 422, "VALIDATION_FAILED", "one of")
	})

	t.Run("users CRUD", func(t *testing.T) {
		r := call(t, "POST", api+"/users", `{"name":"Ada","email":"ada@example.com"}`)
		want(t, r, 201, `"id":1`)
		want(t, call(t, "POST", api+"/users", `{"name":"Ada2","email":"ada@example.com"}`), 409, "EMAIL_TAKEN")
		want(t, call(t, "POST", api+"/users", `{"name":"A","email":"bad"}`), 422, `"field":"name"`, `"field":"email"`)
		want(t, call(t, "GET", api+"/users/1", ""), 200, "Ada")
		want(t, call(t, "GET", api+"/users/99", ""), 404, "USER_NOT_FOUND")
		want(t, call(t, "GET", api+"/users?limit=5", ""), 200, "ada@example.com")
		want(t, call(t, "DELETE", api+"/users/1", ""), 401, "UNAUTHENTICATED") // declares Auth: users:write
		want(t, call(t, "DELETE", api+"/users/1", "", "Authorization", login(t, api, "bob", "builder")), 403, "FORBIDDEN")
		want(t, call(t, "DELETE", api+"/users/1", "", "Authorization", adminAuth), 200)
	})

	t.Run("orders: nested validation, Validate(), idempotency, strict JSON", func(t *testing.T) {
		bad := `{"customer":{"name":"A","email":"x"},"items":[{"sku":"a","qty":1},{"sku":"","qty":99}]}`
		r := call(t, "POST", api+"/samples/orders", bad)
		want(t, r, 422, `"field":"customer.name"`, `"field":"customer.email"`, `"field":"items[1].sku"`, `"field":"items[1].qty"`)
		huge := `{"customer":{"name":"Ada","email":"ada@example.com"},"items":[{"sku":"a","qty":10},{"sku":"b","qty":10},{"sku":"c","qty":10},{"sku":"d","qty":10},{"sku":"e","qty":10},{"sku":"f","qty":1}]}`
		want(t, call(t, "POST", api+"/samples/orders", huge), 422, "ORDER_TOO_LARGE")
		good := `{"customer":{"name":"Ada","email":"ada@example.com"},"items":[{"sku":"BOOK","qty":2}]}`
		first := call(t, "POST", api+"/samples/orders", good, "Idempotency-Key", "k1")
		want(t, first, 201, `"status":"open"`)
		again := call(t, "POST", api+"/samples/orders", good, "Idempotency-Key", "k1")
		if first.json(t)["id"] != again.json(t)["id"] {
			t.Fatal("same Idempotency-Key must return the same order")
		}
		want(t, call(t, "PUT", api+"/samples/orders/1", `{"name":"Grace","email":"grace@example.com"}`), 200, "Grace")
		want(t, call(t, "PATCH", api+"/samples/orders/1/status", `{"status":"shipped","extra":1}`), 400, "INVALID_BODY")
		want(t, call(t, "PATCH", api+"/samples/orders/1/status", `{"status":"nope"}`), 422)
		want(t, call(t, "PATCH", api+"/samples/orders/1/status", `{"status":"shipped"}`), 200, "shipped")
		want(t, call(t, "PATCH", api+"/samples/orders/1/status", `{"status":"cancelled"}`), 409, "ORDER_CLOSED")
		want(t, call(t, "GET", api+"/samples/orders/42", ""), 404, "ORDER_NOT_FOUND")
		want(t, call(t, "POST", api+"/samples/orders", `{"customer":`), 400, "MALFORMED_JSON")
	})

	t.Run("response shapes and behaviour", func(t *testing.T) {
		want(t, call(t, "DELETE", api+"/samples/nothing", ""), 200)
		want(t, call(t, "POST", api+"/samples/accepted", ""), 202, "queued")
		if r := call(t, "GET", api+"/samples/redirect", ""); r.code != 302 || r.hdr.Get("Location") == "" {
			t.Fatalf("%+v", r)
		}
		r := call(t, "GET", api+"/samples/report.csv", "")
		want(t, r, 200, "id,name", "grace")
		if !strings.Contains(r.hdr.Get("Content-Disposition"), "report.csv") {
			t.Fatal("missing attachment header")
		}
		b := api + "/samples/builtin"
		r = call(t, "POST", b+"/created", "")
		want(t, r, 201, "new-gadget")
		if r.hdr.Get("Location") != "/api/v1/samples/builtin/gadgets/100" {
			t.Fatalf("created Location: %v", r.hdr)
		}
		want(t, call(t, "POST", b+"/accepted", ""), 202, "queued")
		r = call(t, "GET", b+"/gadgets?page=2&size=10&sort=-id", "")
		want(t, r, 200, `"total":57`, `"total_pages":6`, `"gadget-47"`)
		if r.hdr.Get("X-Total-Count") != "57" || !strings.Contains(r.hdr.Get("Link"), `rel="next"`) {
			t.Fatalf("offset page headers: %v", r.hdr)
		}
		want(t, call(t, "GET", b+"/gadgets?sort=password", ""), 400, "INVALID_SORT")
		want(t, call(t, "GET", b+"/gadgets?size=500", ""), 422, "VALIDATION_FAILED")
		r = call(t, "GET", b+"/gadgets/stream?limit=5", "")
		want(t, r, 200, `"has_more":true`, "next_cursor")
		next := r.json(t)["next_cursor"].(string)
		want(t, call(t, "GET", b+"/gadgets/stream?limit=5&cursor="+next, ""), 200, `"gadget-06"`)
		want(t, call(t, "GET", b+"/gadgets/stream?cursor=forged", ""), 400, "INVALID_CURSOR")
		r = call(t, "GET", b+"/export.csv", "")
		want(t, r, 200, "id,name", "gadget-02")
		if !strings.Contains(r.hdr.Get("Content-Disposition"), "gadgets.csv") {
			t.Fatalf("csv header: %v", r.hdr)
		}
		r = call(t, "GET", b+"/download", "")
		want(t, r, 200, "hello from a file")
		if !strings.Contains(r.hdr.Get("Content-Disposition"), "hello.txt") || r.hdr.Get("ETag") != `"v1"` {
			t.Fatalf("file headers: %v", r.hdr)
		}
		if r = call(t, "GET", b+"/go", ""); r.code != 303 || r.hdr.Get("Location") == "" {
			t.Fatalf("redirect: %+v", r)
		}
		want(t, call(t, "GET", b+"/cached", ""), 200, "gadget-01")
		if r = call(t, "GET", b+"/cached", "", "If-None-Match", `"gadget-1-v1"`); r.code != 304 {
			t.Fatalf("cached: %+v", r)
		}
		want(t, call(t, "GET", api+"/samples/slow?delay=2s", ""), 504, "TIMEOUT")
		want(t, call(t, "GET", api+"/samples/slow?delay=10ms", ""), 200, "done")
		r = call(t, "GET", api+"/samples/teapot", "")
		want(t, r, 418, "TEAPOT", "try coffee elsewhere")
		if r.hdr.Get("X-Sample-Wrapped") != "yes" {
			t.Fatal("per-endpoint middleware not applied")
		}
		want(t, call(t, "GET", base+"/plain", ""), 200, "plain text")
		r = call(t, "GET", base+"/panic", "")
		want(t, r, 500, "INTERNAL")
		if strings.Contains(r.body, "sample panic") {
			t.Fatal("panic message leaked")
		}
		want(t, call(t, "GET", base+"/nope", ""), 404, "ROUTE_NOT_FOUND")
		want(t, call(t, "POST", api+"/users/1", ""), 405, "METHOD_NOT_ALLOWED")
		if r := call(t, "GET", base+"/hello/x", "", "X-Request-ID", "abc-1"); r.hdr.Get("X-Request-Id") != "abc-1" {
			t.Fatal("request id not propagated")
		}
	})

	t.Run("data layer: migrations, repository, transactions", func(t *testing.T) {
		// Startup applied migrations/001 (the app is "dev"), so the tables exist.
		r := call(t, "POST", api+"/samples/notes", `{"title":"Buy milk","body":"2 litres"}`)
		want(t, r, 201, `"id":1`, `"title":"Buy milk"`)
		want(t, call(t, "GET", api+"/samples/notes/1", ""), 200, "2 litres")
		want(t, call(t, "GET", api+"/samples/notes/99", ""), 404, "NOTE_NOT_FOUND")
		want(t, call(t, "POST", api+"/samples/notes", `{"title":""}`), 422, `"field":"title"`)

		// note + audit row are written together
		want(t, call(t, "GET", api+"/samples/notes-stats", ""), 200, `"notes":1`, `"audit_rows":1`)

		// the create enqueued a job in the same transaction; the worker ran it asynchronously
		waitUntil(t, "the background job to run", func() bool {
			return strings.Contains(call(t, "GET", api+"/samples/note-events", "").body, `"title":"Buy milk"`)
		})
		ev := call(t, "GET", api+"/samples/note-events", "")
		want(t, ev, 200, `"note_id":1`, `"attempts":1`)

		// all-or-nothing: the "fail" title aborts the batch and undoes earlier items
		bad := call(t, "POST", api+"/samples/notes/bulk", `{"titles":["a","b","fail","c"]}`)
		want(t, bad, 422, "BAD_TITLE", `"index":2`)
		want(t, call(t, "GET", api+"/samples/notes-stats", ""), 200, `"notes":1`, `"audit_rows":1`)
		good := call(t, "POST", api+"/samples/notes/bulk", `{"titles":["a","b","c"]}`)
		want(t, good, 201, `"title":"a"`, `"title":"c"`)
		want(t, call(t, "GET", api+"/samples/notes-stats", ""), 200, `"notes":4`, `"audit_rows":4`)
		waitUntil(t, "batch jobs", func() bool {
			return strings.Count(call(t, "GET", api+"/samples/note-events", "").body, `"note_id"`) == 4
		})
		if strings.Contains(call(t, "GET", api+"/samples/note-events", "").body, `"title":"b"`) && strings.Count(call(t, "GET", api+"/samples/note-events", "").body, `"title":"a"`) != 1 {
			t.Fatal("the rolled-back batch must not have enqueued jobs for its earlier items")
		}

		want(t, call(t, "GET", api+"/samples/notes?limit=2&offset=1", ""), 200, `"title":"a"`, `"title":"b"`)

		// reads go through the cache: 1 database read, then hits
		for range 3 {
			want(t, call(t, "GET", api+"/samples/notes/1", ""), 200, "Buy milk")
		}
		cs := call(t, "GET", api+"/samples/cache-stats", "")
		want(t, cs, 200, `"notes"`)
		notes := cs.json(t)["notes"].(map[string]any)
		if notes["Loads"].(float64) < 1 || notes["Hits"].(float64) < 2 {
			t.Fatalf("repeat reads must be cache hits: %v", notes)
		}
		loadsBefore := notes["Loads"].(float64)
		call(t, "GET", api+"/samples/notes/1", "")
		after := call(t, "GET", api+"/samples/cache-stats", "").json(t)["notes"].(map[string]any)
		if after["Loads"].(float64) != loadsBefore {
			t.Fatal("a cached read must not touch the database")
		}
		want(t, call(t, "DELETE", api+"/samples/notes/1", ""), 401, "UNAUTHENTICATED")
		want(t, call(t, "DELETE", api+"/samples/notes/1", "", "Authorization", adminAuth), 200)
		want(t, call(t, "GET", api+"/samples/notes/1", ""), 404, "NOTE_NOT_FOUND") // the delete invalidated the cached copy
		want(t, call(t, "DELETE", api+"/samples/notes/1", "", "Authorization", adminAuth), 404, "NOTE_NOT_FOUND")
		want(t, call(t, "GET", api+"/samples/notes-stats", ""), 200, `"notes":3`, `"audit_rows":5`) // delete wrote an audit row
	})

	t.Run("messaging: outbox, consumer, inbox, dead letters", func(t *testing.T) {
		// Notes created so far each emitted NoteCreated through the outbox; the consumer indexed them.
		waitUntil(t, "the read model to catch up", func() bool {
			idx := call(t, "GET", api+"/samples/note-index", "").body
			for _, title := range []string{"Buy milk", "a", "b", "c"} { // consumed concurrently: wait for every one
				if !strings.Contains(idx, `"Title":"`+title+`"`) {
					return false
				}
			}
			return true
		})

		// The batch ["a","b","fail","c"] rolled back, then ["a","b","c"] committed: if the first had
		// emitted events the index would hold duplicates of a and b (and an entry for "fail").
		idx := call(t, "GET", api+"/samples/note-index", "").body
		for title, n := range map[string]int{"a": 1, "b": 1, "c": 1, "fail": 0} {
			if got := strings.Count(idx, `"Title":"`+title+`"`); got != n {
				t.Fatalf("title %q appears %d times, want %d: a rolled-back transaction must not emit events\n%s", title, got, n, idx)
			}
		}

		// A message the consumer rejects permanently goes to the dead-letter topic, with the reason.
		want(t, call(t, "POST", api+"/samples/notes", `{"title":"poison: bad"}`), 201)
		waitUntil(t, "the dead letter", func() bool {
			return strings.Contains(call(t, "GET", api+"/samples/dead-letters", "").body, "title is not indexable")
		})
		dl := call(t, "GET", api+"/samples/dead-letters", "")
		want(t, dl, 200, `"topic":"notes.created.dlq"`, `"attempts":"1"`, `"group":"note-index"`, `poison: bad`)
		if strings.Contains(call(t, "GET", api+"/samples/note-index", "").body, "poison") {
			t.Fatal("a dead-lettered message must not be indexed")
		}

		// At-least-once delivery: the same event delivered again (a relay crash, a broker redelivery)
		// must not create a second index row, thanks to the inbox.
		var broker messaging.Broker
		if err := app.Container().Invoke(func(b messaging.Broker) { broker = b }); err != nil {
			t.Fatal(err)
		}
		dup, _ := NoteCreatedTopic.Message(context.Background(), NoteCreatedEvent{NoteID: 9001, Title: "delivered twice"}, messaging.WithID("evt-dup-1"))
		for range 3 {
			if err := broker.Publish(context.Background(), dup); err != nil {
				t.Fatal(err)
			}
		}
		waitUntil(t, "the duplicate to be consumed", func() bool {
			return strings.Contains(call(t, "GET", api+"/samples/note-index", "").body, `"Title":"delivered twice"`)
		})
		time.Sleep(300 * time.Millisecond) // let the other two deliveries arrive
		if n := strings.Count(call(t, "GET", api+"/samples/note-index", "").body, "delivered twice"); n != 1 {
			t.Fatalf("three deliveries of one event must produce one effect, got %d", n)
		}
	})

	t.Run("jobs: retries and the queue", func(t *testing.T) {
		want(t, call(t, "POST", api+"/samples/notes", `{"title":"flaky: retry me"}`), 201)
		waitUntil(t, "the flaky job to succeed on its retry", func() bool {
			return strings.Contains(call(t, "GET", api+"/samples/note-events", "").body, `"title":"flaky: retry me"`)
		})
		ev := call(t, "GET", api+"/samples/note-events", "").body
		if !strings.Contains(ev, `"attempts":2`) {
			t.Fatalf("the job failed once and succeeded on the second attempt: %s", ev)
		}
		waitUntil(t, "queue drained", func() bool {
			return strings.Contains(call(t, "GET", api+"/samples/job-stats", "").body, `"pending":0`) &&
				strings.Contains(call(t, "GET", api+"/samples/job-stats", "").body, `"running":0`)
		})
		want(t, call(t, "GET", api+"/samples/job-stats", ""), 200, `"dead":0`)
	})

	t.Run("tracing: one trace from the request through the database, the job and the consumer", func(t *testing.T) {
		const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		const callerSpan = "00f067aa0ba902b7"
		spans.Reset()
		r := call(t, "POST", api+"/samples/notes", `{"title":"traced note"}`,
			"Traceparent", "00-"+traceID+"-"+callerSpan+"-01")
		want(t, r, 201)

		// the job and the outbox-relayed event are processed asynchronously
		have := func() map[string]bool {
			names := map[string]bool{}
			for _, s := range spans.GetSpans() {
				if s.SpanContext.TraceID().String() == traceID {
					names[s.Name] = true
				}
			}
			return names
		}
		waitUntil(t, "the async spans", func() bool {
			n := have()
			return n["job notes.created"] && n["process notes.created"]
		})
		names := have()
		for _, want := range []string{
			"POST /api/v1/samples/notes", // the server span, named by route
			"db.transaction", "INSERT",   // the transaction and its statements
			"enqueue notes.created", // the job being enqueued, in the request's transaction
			"job notes.created",     // ...and run later by a worker
			"process notes.created", // the event published through the outbox, consumed asynchronously
		} {
			if !names[want] {
				t.Errorf("trace %s is missing a %q span; has %v", traceID, want, names)
			}
		}
		for _, s := range spans.GetSpans() {
			if s.Name == "POST /api/v1/samples/notes" {
				if s.Parent.SpanID().String() != callerSpan || !s.Parent.IsRemote() {
					t.Errorf("the server span must be a child of the caller's span: %+v", s.Parent)
				}
			}
		}

		// an error response names the trace so a bug report leads straight to it
		bad := call(t, "POST", api+"/samples/notes", `{"title":""}`, "Traceparent", "00-"+traceID+"-"+callerSpan+"-01")
		if got := bad.json(t)["trace_id"]; got != traceID {
			t.Errorf("problem responses carry the trace id, got %v", got)
		}
	})

	t.Run("outbound HTTP: retries, tracing, error mapping", func(t *testing.T) {
		const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		spans.Reset()
		r := call(t, "GET", api+"/samples/upstream/7", "", "Traceparent", "00-"+traceID+"-00f067aa0ba902b7-01", "X-Request-ID", "req-up-1")
		want(t, r, 200, `"id":7`, `"kind":"b"`) // the first upstream call returned 503; the client retried transparently

		upstreamStub.Lock()
		calls, hdrs := upstreamStub.calls, append([]http.Header(nil), upstreamStub.headers...)
		upstreamStub.Unlock()
		if calls != 2 {
			t.Fatalf("one failed try plus one retry, got %d upstream calls", calls)
		}
		for i, h := range hdrs {
			if !strings.Contains(h.Get("Traceparent"), traceID) || h.Get("X-Request-Id") != "req-up-1" {
				t.Errorf("attempt %d: the trace and request id must be forwarded to the upstream: %v", i, h)
			}
		}
		attempts := 0
		for _, s := range spans.GetSpans() {
			if s.SpanKind == oteltrace.SpanKindClient && s.SpanContext.TraceID().String() == traceID && strings.HasPrefix(s.Name, "GET 127.0.0.1") {
				attempts++
			}
		}
		if attempts != 2 {
			t.Errorf("each attempt is a client span in the request's trace, got %d", attempts)
		}

		// a 4xx from the upstream is the caller's problem, reported as 502 with a precise code
		bad := call(t, "GET", api+"/samples/upstream/404", "")
		want(t, bad, 502, "UPSTREAM_REJECTED")
		if strings.Contains(bad.body, "warming") || strings.Contains(bad.body, "127.0.0.1") {
			t.Error("upstream details must not leak into our error response")
		}
	})

	t.Run("metrics: the same data goes out over OTLP", func(t *testing.T) {
		var pusher *otel.MetricsPusher
		if err := app.Container().Invoke(func(p *otel.MetricsPusher) { pusher = p }); err != nil {
			t.Fatal(err)
		}
		if err := pusher.Push(context.Background()); err != nil {
			t.Fatal(err)
		}
		exportedMetrics.mu.Lock()
		rm := exportedMetrics.last
		exportedMetrics.mu.Unlock()
		if rm == nil {
			t.Fatal("nothing was exported")
		}
		have := map[string]metricdata.Metrics{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				have[m.Name] = m
			}
		}
		// one pipeline, every source: HTTP, database pool, caches, jobs, messaging, outbox, HTTP client, runtime
		for _, name := range []string{"http_server_requests", "http_server_request_duration_seconds", "db_pool_max_open_connections",
			"cache_hits", "jobs_processed", "messaging_consumed", "outbox_published", "http_client_requests", "go_goroutines"} {
			if _, ok := have[name]; !ok {
				t.Errorf("metric %q was not exported; have %d metrics", name, len(have))
			}
		}
		h, ok := have["http_server_request_duration_seconds"].Data.(metricdata.Histogram[float64])
		if !ok || len(h.DataPoints) == 0 || h.DataPoints[0].Count == 0 {
			t.Fatalf("HTTP latency goes out as a histogram with its buckets: %+v", have["http_server_request_duration_seconds"].Data)
		}
		if v, _ := rm.Resource.Set().Value("service.name"); v.AsString() != "e2e" {
			t.Errorf("the resource names the service: %v", rm.Resource)
		}
	})

	t.Run("operations: probes, metrics, runtime inspection", func(t *testing.T) {
		// readiness discovers the database by itself (db.DB implements graft.HealthChecker)
		r := call(t, "GET", base+"/readyz", "")
		want(t, r, 200, `"status":"UP"`, `"database"`, `"lifecycle"`)
		want(t, call(t, "GET", base+"/healthz", ""), 200, `"UP"`)
		want(t, call(t, "GET", base+"/startupz", ""), 200)

		// metrics: per-route HTTP metrics, DB pool stats, runtime and app info
		m := call(t, "GET", base+"/metrics", "")
		want(t, m, 200,
			`http_server_requests_total{method="GET",route="/api/v1/samples/params/{id}",status="200"}`,
			`db_pool_max_open_connections{driver="sqlite"} 4`, // config.yaml: a small pool for SQLite
			`http_client_requests_total{client="upstream"`, `http_client_retries_total{client="upstream"} 1`,
			`outbox_published_total`, `outbox_relay_active 1`, `messaging_consumed_total{group="note-index",outcome="processed",topic="notes.created"}`,
			`jobs_processed_total{job="notes.created",outcome="succeeded"}`, `jobs_queue_depth{state="pending"}`,
			`cache_hits_total{cache="notes"}`, `cache_entries{cache="notes"}`,
			"go_goroutines ", `graft_app_info{`, `name="e2e"`)
		if strings.Contains(m.body, "/api/v1/samples/params/7") {
			t.Fatal("raw paths must never be metric labels")
		}

		// runtime log level
		want(t, call(t, "GET", base+"/_graft/loggers", ""), 200, `"managed":false`) // the test injects its own logger
		want(t, call(t, "GET", base+"/_graft/beans", ""), 200, "db.DB", "actuator.Management")
		want(t, call(t, "GET", base+"/_graft/info", ""), 200, `"state":"ready"`)
		want(t, call(t, "GET", base+"/_graft/routes", ""), 200, "notes.create")
		if r := call(t, "GET", base+"/_graft/config", ""); strings.Contains(r.body, "mode=memory") {
			t.Fatal("secrets must stay masked in the management endpoints too")
		}
	})

	t.Run("authentication: login, tokens, API keys", func(t *testing.T) {
		wrong := call(t, "POST", api+"/auth/token", `{"username":"ada","password":"nope"}`)
		unknown := call(t, "POST", api+"/auth/token", `{"username":"mallory","password":"nope"}`)
		want(t, wrong, 401, "INVALID_LOGIN")
		if wrong.body[strings.Index(wrong.body, `"msg"`):strings.Index(wrong.body, `"request_id"`)] !=
			unknown.body[strings.Index(unknown.body, `"msg"`):strings.Index(unknown.body, `"request_id"`)] {
			t.Fatal("a wrong password and an unknown user must be indistinguishable")
		}
		want(t, call(t, "POST", api+"/auth/token", `{"username":"ada"}`), 422, `"field":"password"`)

		want(t, call(t, "GET", api+"/admin/whoami", ""), 401, "UNAUTHENTICATED")
		r := call(t, "GET", api+"/admin/whoami", "", "Authorization", adminAuth, "X-Tenant", "acme")
		want(t, r, 200, `"subject":"ada"`, `"tenant":"acme"`, `"request_id"`)

		bob := login(t, api, "bob", "builder")
		want(t, call(t, "POST", api+"/admin/purge", "", "Authorization", bob), 403, "FORBIDDEN")
		want(t, call(t, "POST", api+"/admin/purge", "", "Authorization", adminAuth), 200, "ada")

		// machine access with an API key; bob's token lacks the reports:read scope
		want(t, call(t, "GET", api+"/reports", "", "X-API-Key", "demo-service-key"), 200, "reporting-service")
		want(t, call(t, "GET", api+"/reports", "", "X-API-Key", "wrong-key"), 401)
		want(t, call(t, "GET", api+"/reports", "", "Authorization", bob), 403)

		// any-of roles, limited to logins: admin and support pass, a plain user and an API key do not
		want(t, call(t, "GET", api+"/admin/audit", "", "Authorization", adminAuth), 200, `"source":"jwt"`)
		want(t, call(t, "GET", api+"/admin/audit", "", "Authorization", login(t, api, "sam", "sam-pw")), 200, "sam")
		want(t, call(t, "GET", api+"/admin/audit", "", "Authorization", bob), 403, "FORBIDDEN")
		want(t, call(t, "GET", api+"/admin/audit", "", "X-API-Key", "demo-service-key"), 403, "FORBIDDEN")
		want(t, call(t, "GET", api+"/admin/audit", ""), 401, "UNAUTHENTICATED")

		// a forged token is rejected, even on an endpoint that is open
		forged := "Bearer " + strings.Replace(strings.TrimPrefix(adminAuth, "Bearer "), ".", "x.", 2)
		want(t, call(t, "GET", base+"/hello/ada", "", "Authorization", forged), 401, "INVALID_CREDENTIALS")

		// CORS is configured for the front end only
		pre := call(t, "OPTIONS", api+"/admin/whoami", "", "Origin", "http://localhost:3000", "Access-Control-Request-Method", "GET")
		if pre.code != 204 || pre.hdr.Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
			t.Fatalf("preflight: %d %v", pre.code, pre.hdr)
		}
		bad := call(t, "OPTIONS", api+"/admin/whoami", "", "Origin", "http://evil.example", "Access-Control-Request-Method", "GET")
		if bad.hdr.Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("other origins must not be allowed")
		}
	})

	t.Run("constructors are wired through generated adapters", func(t *testing.T) {
		// graft generate emits a typed adapter for every named constructor; the
		// closures stay reflective. GRAFT_NO_CODEGEN forces reflection everywhere.
		want := 16
		if os.Getenv("GRAFT_NO_CODEGEN") != "" {
			want = 0
		}
		if got := app.Container().TypedProviders(); got != want {
			t.Errorf("typed providers = %d, want %d", got, want)
		}
	})

	t.Run("docs describe everything", func(t *testing.T) {
		r := call(t, "GET", base+"/_graft/docs/api.json", "")
		var d web.Descriptor
		if err := json.Unmarshal([]byte(r.body), &d); err != nil {
			t.Fatal(err)
		}
		names := map[string]web.EndpointDoc{}
		// graft generate: binders/validators are generated code, and Go doc comments feed the docs
		for _, e := range d.Endpoints {
			// endpoints with no request input never need binding, so they are reflection-free either way
			if want := os.Getenv("GRAFT_NO_CODEGEN") == "" || e.RequestType == ""; e.Generated != want {
				t.Errorf("%s: generated=%v, but GRAFT_NO_CODEGEN=%q", e.Name, e.Generated, os.Getenv("GRAFT_NO_CODEGEN"))
			}
		}
		if got := d.Types["User"].Doc; got != "User is the public representation of an account." {
			t.Errorf("a Go doc comment should become the type's description, got %q", got)
		}
		for _, e := range d.Endpoints {
			if e.Name == "" {
				t.Errorf("%s %s has no name: every route must be a named typed endpoint", e.Method, e.Path)
			}
			names[e.Name] = e
		}
		for _, n := range []string{"users.get", "samples.params", "orders.create", "orders.set_status", "samples.slow",
			"samples.old", "samples.upstream", "samples.note_index", "samples.dead_letters", "samples.note_events", "samples.job_stats", "samples.cache_stats", "notes.create", "notes.bulk_create", "notes.stats", "admin.whoami", "admin.audit", "auth.token", "reports.list", "samples.config", "samples.di", "samples.csv", "hello", "samples.plain", "samples.panic"} {
			if _, ok := names[n]; !ok {
				t.Errorf("endpoint %s missing from docs", n)
			}
		}
		if names["samples.old"].Deprecated == nil || names["admin.purge"].Auth == nil || names["samples.slow"].Behaviour == nil {
			t.Error("lifecycle/auth/behaviour not described")
		}
		codes := map[string]bool{}
		for _, e := range d.Errors {
			codes[e.Code] = true
		}
		for _, c := range []string{"EMAIL_TAKEN", "ORDER_CLOSED", "TEAPOT", "VALIDATION_FAILED", "TIMEOUT"} {
			if !codes[c] {
				t.Errorf("error %s missing from catalog", c)
			}
		}
		for _, e := range d.Endpoints {
			if strings.HasPrefix(e.Name, "actuator.") || strings.HasPrefix(e.Path, "/_graft/") && !strings.HasPrefix(e.Path, "/_graft/docs") {
				t.Errorf("management endpoint %s leaked into the API docs", e.Path)
			}
		}
		for _, ty := range []string{"User", "Order", "Customer", "OrderItem", "WhoAmI", "ConfigView"} {
			if d.Types[ty] == nil {
				t.Errorf("type %s missing", ty)
			}
		}
		if ui := call(t, "GET", base+"/_graft/docs/", ""); ui.code != 200 || !strings.Contains(ui.body, "Graft Docs") {
			t.Fatalf("docs UI: %d", ui.code)
		}
	})
}

var loginCache sync.Map // user -> header; PBKDF2 at 600k iterations is deliberately slow

// login returns an "Authorization" header value for the user.
func login(t *testing.T, api, user, pass string) string {
	t.Helper()
	if h, ok := loginCache.Load(user); ok {
		return h.(string)
	}
	r := call(t, "POST", api+"/auth/token", `{"username":"`+user+`","password":"`+pass+`"}`)
	if r.code != 200 {
		t.Fatalf("login %s: %d %s", user, r.code, r.body)
	}
	h := "Bearer " + r.json(t)["access_token"].(string)
	loginCache.Store(user, h)
	return h
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestInvalidFeatureConfigFailsStartup(t *testing.T) {
	cfg := config.FromMap(map[string]any{
		"database": map[string]any{"driver": "sqlite", "dsn": "file:invalid?mode=memory",
			"datasources": map[string]any{"reporting": map[string]any{"driver": "sqlite", "dsn": "file:invalid_reporting?mode=memory"}}},
		"tenant_database": map[string]any{"driver": "sqlite", "dsn": "file:invalid_{tenant}?mode=memory"},
		"features":        map[string]any{"greeting_style": "whisper", "max_items": 0}})
	openers := func() int { // database/sql pools running (one per open *sql.DB)
		buf := make([]byte, 8<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "database/sql.(*DB).connectionOpener")
	}
	before := openers()
	_, err := graft.New(append(appOptions(), graft.WithConfig(cfg),
		graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))...)
	if err == nil || !strings.Contains(err.Error(), "features.greeting_style") || !strings.Contains(err.Error(), "features.max_items") {
		t.Fatalf("want both problems reported at once, got: %v", err)
	}
	// The databases built before the configuration error (default and
	// reporting) are closed again: a failed startup leaves no pool running.
	deadline := time.Now().Add(2 * time.Second)
	for openers() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := openers() - before; n > 0 {
		t.Fatalf("the failed startup left %d database pool(s) open", n)
	}
}
