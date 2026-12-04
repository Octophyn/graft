package otel

import (
	"context"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// memLogs is an in-memory sdklog.Exporter.
type memLogs struct {
	mu   sync.Mutex
	recs []sdklog.Record
}

func (m *memLogs) Export(_ context.Context, rs []sdklog.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range rs {
		m.recs = append(m.recs, r.Clone())
	}
	return nil
}
func (m *memLogs) Shutdown(context.Context) error   { return nil }
func (m *memLogs) ForceFlush(context.Context) error { return nil }

func (m *memLogs) find(body string) (sdklog.Record, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.recs {
		if r.Body().AsString() == body {
			return r, true
		}
	}
	return sdklog.Record{}, false
}

// TestLogsAreExportedWithTraceContext runs an application with the
// telemetry module and an in-memory logs exporter: a record logged inside a
// span carries that span's trace id and the request id, records below
// logs_level are not exported, and stopping the application flushes.
func TestLogsAreExportedWithTraceContext(t *testing.T) {
	logs := &memLogs{}
	app, err := graft.New(graft.Name("orders"), graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{
		"telemetry": map[string]any{"exporter": "none", "logs_exporter": "stdout", "logs_level": "info"}})),
		Module(WithLogExporter(logs)))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	rctx := graft.WithRequestID(ctx, "rid-7")
	sctx, span := graft.StartSpan(rctx, graft.SpanServer, "GET /orders")
	app.Logger().InfoContext(sctx, "order listed", "count", 3)
	app.Logger().DebugContext(sctx, "too detailed")
	span.End(nil)
	traceID := graft.TraceID(sctx)
	if err := app.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	r, ok := logs.find("order listed")
	if !ok {
		t.Fatal("the record was not exported")
	}
	if r.TraceID().String() != traceID || traceID == "" {
		t.Fatalf("the record links to trace %s, the span is %s", r.TraceID(), traceID)
	}
	if r.Severity().String() != "INFO" {
		t.Fatalf("severity %v", r.Severity())
	}
	got := map[string]string{}
	r.WalkAttributes(func(kv attribute.KeyValue) bool { got[string(kv.Key)] = kv.Value.Emit(); return true })
	for k, want := range map[string]string{"count": "3", "request_id": "rid-7", "app": "orders"} {
		if got[k] != want {
			t.Errorf("attribute %s = %q, want %q (all: %v)", k, got[k], want, got)
		}
	}
	if _, ok := logs.find("too detailed"); ok {
		t.Fatal("a record below telemetry.logs_level was exported")
	}
	if !strings.Contains(r.Resource().String(), "orders") {
		t.Fatalf("the resource names the service: %v", r.Resource())
	}
}

func TestLogsLevelIsValidated(t *testing.T) {
	_, err := NewLogExporter(Config{Enabled: true, LogsExporter: "none", LogsLevel: "chatty"}, graft.Info{}, nil)
	if err == nil || !strings.Contains(err.Error(), "logs_level") {
		t.Fatalf("%v", err)
	}
}
