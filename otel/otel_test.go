package otel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func cfg() Config {
	return Config{Enabled: true, Exporter: "none", SampleRatio: 1, BatchTimeout: time.Second, ExportTimeout: time.Second}
}

// started builds telemetry with a synchronous in-memory exporter and installs it.
func started(t *testing.T, mod func(*Config)) (*Telemetry, *tracetest.InMemoryExporter) {
	t.Helper()
	c := cfg()
	if mod != nil {
		mod(&c)
	}
	exp := tracetest.NewInMemoryExporter()
	tel, err := New(c, graft.Info{Name: "orders", Version: "1.2.3", Profile: "staging"}, quiet,
		WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(exp)))
	if err != nil {
		t.Fatal(err)
	}
	if err := tel.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Stop(context.Background()) })
	return tel, exp
}

func spanNamed(t *testing.T, exp *tracetest.InMemoryExporter, name string) tracetest.SpanStub {
	t.Helper()
	for _, s := range exp.GetSpans() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no span %q in %v", name, exp.GetSpans())
	return tracetest.SpanStub{}
}

func attr(s tracetest.SpanStub, key string) any {
	for _, a := range s.Attributes {
		if string(a.Key) == key {
			return a.Value.AsInterface()
		}
	}
	return nil
}

func TestSpansAreExportedWithKindAttributesStatusAndResource(t *testing.T) {
	_, exp := started(t, nil)
	ctx, root := graft.StartSpan(context.Background(), graft.SpanServer, "GET /x", graft.StringAttr("http.route", "/x"), graft.IntAttr("n", 3), graft.BoolAttr("b", true))
	_, child := graft.StartSpan(ctx, graft.SpanClient, "SELECT", graft.StringAttr("db.system", "postgres"))
	child.End(errors.New("connection reset"))
	root.SetName("GET /renamed")
	root.SetAttrs(graft.IntAttr("http.response.status_code", 200))
	root.End(nil)

	r := spanNamed(t, exp, "GET /renamed")
	c := spanNamed(t, exp, "SELECT")
	if r.SpanKind != oteltrace.SpanKindServer || c.SpanKind != oteltrace.SpanKindClient {
		t.Fatalf("%v %v", r.SpanKind, c.SpanKind)
	}
	if attr(r, "http.route") != "/x" || attr(r, "n") != int64(3) || attr(r, "b") != true || attr(r, "http.response.status_code") != int64(200) {
		t.Fatalf("%v", r.Attributes)
	}
	if c.Parent.SpanID() != r.SpanContext.SpanID() || c.SpanContext.TraceID() != r.SpanContext.TraceID() {
		t.Fatal("a child shares its parent's trace and points at it")
	}
	if c.Status.Code.String() != "Error" || c.Status.Description != "connection reset" || len(c.Events) != 1 {
		t.Fatalf("a failed span is marked and records the error: %+v", c.Status)
	}
	if r.Status.Code.String() == "Error" {
		t.Fatal("a successful span stays unset")
	}
	res := map[string]string{}
	for _, a := range r.Resource.Attributes() {
		res[string(a.Key)] = a.Value.Emit()
	}
	if res["service.name"] != "orders" || res["service.version"] != "1.2.3" || res["deployment.environment.name"] != "staging" {
		t.Fatalf("every span says which service, version and environment produced it: %v", res)
	}
}

func TestServiceNameCanBeOverridden(t *testing.T) {
	_, exp := started(t, func(c *Config) { c.ServiceName = "orders-api" })
	_, s := graft.StartSpan(context.Background(), graft.SpanInternal, "x")
	s.End(nil)
	for _, a := range spanNamed(t, exp, "x").Resource.Attributes() {
		if string(a.Key) == "service.name" && a.Value.Emit() != "orders-api" {
			t.Fatalf("%v", a)
		}
	}
}

var traceparent = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-0[01]$`)

func TestW3CPropagationRoundTrip(t *testing.T) {
	_, exp := started(t, nil)
	ctx, producer := graft.StartSpan(context.Background(), graft.SpanProducer, "publish")
	carrier := graft.InjectContext(ctx)
	producer.End(nil)
	if !traceparent.MatchString(carrier["traceparent"]) {
		t.Fatalf("must be a valid W3C traceparent: %v", carrier)
	}
	// Another process, later: continues the trace from the carrier.
	remote := graft.ExtractContext(context.Background(), carrier)
	_, consumer := graft.StartSpan(remote, graft.SpanConsumer, "process")
	consumer.End(nil)
	p, c := spanNamed(t, exp, "publish"), spanNamed(t, exp, "process")
	if c.SpanContext.TraceID() != p.SpanContext.TraceID() || c.Parent.SpanID() != p.SpanContext.SpanID() || !c.Parent.IsRemote() {
		t.Fatalf("the consumer is a child of the producer, in one trace: %+v", c.Parent)
	}
	if graft.InjectContext(context.Background()) != nil {
		t.Fatal("with no active span there is nothing to propagate")
	}
}

func TestIncomingTraceparentFromAnotherService(t *testing.T) {
	_, exp := started(t, nil)
	in := map[string]string{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
	ctx := graft.ExtractContext(context.Background(), in)
	ctx, s := graft.StartSpan(ctx, graft.SpanServer, "GET /x")
	s.End(nil)
	got := spanNamed(t, exp, "GET /x")
	if got.SpanContext.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" || got.Parent.SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("a request continues the caller's trace: %+v", got)
	}
	if graft.TraceID(ctx) != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatal("logs inside the request carry the same trace id as the caller's")
	}
}

func TestLogsGetTheOpenTelemetryIDs(t *testing.T) {
	_, exp := started(t, nil)
	ctx, s := graft.StartSpan(context.Background(), graft.SpanServer, "x")
	s.End(nil)
	got := spanNamed(t, exp, "x")
	if graft.TraceID(ctx) != got.SpanContext.TraceID().String() || graft.SpanID(ctx) != got.SpanContext.SpanID().String() {
		t.Fatal("the ids placed in the context for logging must be the ones exported")
	}
}

func TestSamplingRatioAndParentDecision(t *testing.T) {
	t.Run("ratio 0 records nothing but ids and propagation still work", func(t *testing.T) {
		_, exp := started(t, func(c *Config) { c.SampleRatio = 0 })
		ctx, s := graft.StartSpan(context.Background(), graft.SpanServer, "unsampled")
		carrier := graft.InjectContext(ctx)
		s.End(nil)
		if len(exp.GetSpans()) != 0 {
			t.Fatal("nothing should be exported at ratio 0")
		}
		if graft.TraceID(ctx) == "" || !strings.HasSuffix(carrier["traceparent"], "-00") {
			t.Fatalf("an unsampled trace still has ids (for logs) and propagates with the sampled flag off: %q %v", graft.TraceID(ctx), carrier)
		}
	})
	t.Run("a sampled parent forces recording even at ratio 0", func(t *testing.T) {
		_, exp := started(t, func(c *Config) { c.SampleRatio = 0 })
		in := map[string]string{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
		_, s := graft.StartSpan(graft.ExtractContext(context.Background(), in), graft.SpanServer, "joined")
		s.End(nil)
		if len(exp.GetSpans()) != 1 {
			t.Fatal("a distributed trace the caller decided to keep must not be half recorded")
		}
	})
	t.Run("an unsampled parent suppresses recording even at ratio 1", func(t *testing.T) {
		_, exp := started(t, nil)
		in := map[string]string{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"}
		_, s := graft.StartSpan(graft.ExtractContext(context.Background(), in), graft.SpanServer, "dropped")
		s.End(nil)
		if len(exp.GetSpans()) != 0 {
			t.Fatal("the caller chose not to sample")
		}
	})
}

func TestStopFlushesAndUninstalls(t *testing.T) {
	c := cfg()
	exp := tracetest.NewInMemoryExporter()
	tel, _ := New(c, graft.Info{Name: "x"}, quiet, WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(exp)))
	if graft.TracingEnabled() {
		t.Fatal("nothing is installed until Start")
	}
	_ = tel.Start(context.Background())
	if !graft.TracingEnabled() {
		t.Fatal("Start installs the tracer")
	}
	if err := tel.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if graft.TracingEnabled() {
		t.Fatal("Stop removes it")
	}
}

func TestDisabledInstallsNothing(t *testing.T) {
	tel, err := New(Config{Enabled: false}, graft.Info{Name: "x"}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	_ = tel.Start(context.Background())
	if graft.TracingEnabled() {
		t.Fatal("telemetry.enabled: false must leave every instrumented call a no-op")
	}
	_ = tel.Stop(context.Background())
}

// ---- exporters

func TestOTLPExporterSendsSpansToTheCollector(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotType, gotAuth string
	var gotSize int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotType, gotAuth, gotSize = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Authorization"), len(b)
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := cfg()
	c.Exporter, c.Endpoint, c.Insecure = "otlp", srv.URL+"/collector", true
	c.Headers = []string{"Authorization=Bearer secret-key"}
	tel, err := New(c, graft.Info{Name: "x"}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	_ = tel.Start(context.Background())
	_, s := graft.StartSpan(context.Background(), graft.SpanServer, "exported")
	s.End(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tel.Stop(ctx); err != nil { // shutdown flushes the batch
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/collector/v1/traces" || gotType != "application/x-protobuf" || gotAuth != "Bearer secret-key" || gotSize == 0 {
		t.Fatalf("path=%q type=%q auth=%q size=%d", gotPath, gotType, gotAuth, gotSize)
	}
}

func TestExporterConfigurationMistakesAreReported(t *testing.T) {
	info := graft.Info{Name: "x"}
	for name, c := range map[string]struct {
		mod  func(*Config)
		want string
	}{
		"otlp without an endpoint": {func(c *Config) { c.Exporter = "otlp" }, "needs telemetry.endpoint"},
		"not a URL":                {func(c *Config) { c.Exporter, c.Endpoint = "otlp", "collector:4318" }, "http:// or https://"},
		"plain http needs consent": {func(c *Config) { c.Exporter, c.Endpoint = "otlp", "http://collector:4318" }, "telemetry.insecure"},
	} {
		t.Run(name, func(t *testing.T) {
			cc := cfg()
			c.mod(&cc)
			if _, err := New(cc, info, quiet); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
	if _, err := New(Config{Enabled: true, Exporter: "stdout", SampleRatio: 1, BatchTimeout: time.Second, ExportTimeout: time.Second}, info, quiet); err != nil {
		t.Fatalf("stdout needs no setup: %v", err)
	}
}

func TestModuleConfigValidationAndLifecycle(t *testing.T) {
	bad := config.FromMap(map[string]any{"telemetry": map[string]any{"exporter": "jaeger", "sample_ratio": 2}})
	_, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(bad), Module())
	if err == nil || !strings.Contains(err.Error(), "telemetry.exporter") || !strings.Contains(err.Error(), "telemetry.sample_ratio") {
		t.Fatalf("%v", err)
	}
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{})), Module())
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !graft.TracingEnabled() {
		t.Fatal("starting the application turns tracing on")
	}
	if err := app.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if graft.TracingEnabled() {
		t.Fatal("and stopping it turns tracing off")
	}
}

func BenchmarkStartSpanSampled(b *testing.B) {
	exp := tracetest.NewInMemoryExporter()
	tel, _ := New(cfg(), graft.Info{Name: "x"}, quiet, WithSpanProcessor(sdktrace.NewSimpleSpanProcessor(exp)))
	_ = tel.Start(context.Background())
	defer tel.Stop(context.Background())
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_, s := graft.StartSpan(ctx, graft.SpanClient, "SELECT", graft.StringAttr("db.system", "postgres"))
		s.End(nil)
		exp.Reset()
	}
}
