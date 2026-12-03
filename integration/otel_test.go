package integration

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/otel"
)

// Spans leave the process as OTLP/HTTP and arrive at a real OpenTelemetry
// Collector, with the service name and attributes intact.
func TestOTLPTracesReachARealCollector(t *testing.T) {
	ep := need(t, "GRAFT_IT_OTLP_ENDPOINT")
	if exec.Command("podman", "inspect", "graft-it-otel").Run() != nil {
		t.Skip("container graft-it-otel not running")
	}
	name := "it-service-" + time.Now().Format("150405")
	tel, err := otel.New(otel.Config{Enabled: true, ServiceName: name, Exporter: "otlp", Endpoint: "http://" + ep, Insecure: true,
		SampleRatio: 1, BatchTimeout: 200 * time.Millisecond, ExportTimeout: 5 * time.Second,
		MetricsExporter: "none", MetricsInterval: time.Second}, graft.Info{Name: "x", Version: "9.9.9", Profile: "test"}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := tel.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, span := graft.StartSpan(context.Background(), graft.SpanInternal, "it.checkout", graft.StringAttr("order.id", "o-123"))
	_, child := graft.StartSpan(ctx, graft.SpanInternal, "it.checkout.charge")
	child.End(nil)
	span.End(nil)
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Stop(sctx); err != nil { // flushes
		t.Fatalf("flush: %v", err)
	}
	eventually(t, "the collector to log the spans", 15*time.Second, func() bool {
		out, _ := exec.Command("podman", "logs", "graft-it-otel").CombinedOutput()
		s := string(out)
		return strings.Contains(s, name) && strings.Contains(s, "it.checkout.charge") && strings.Contains(s, "order.id") && strings.Contains(s, "o-123")
	})
}

// itMetrics is a component that reports one counter and one histogram.
type itMetrics struct{ name string }

func (m itMetrics) Metrics() []graft.MetricSample {
	return []graft.MetricSample{
		{Name: m.name + "_total", Help: "integration counter", Kind: graft.Counter, Labels: map[string]string{"route": "/it"}, Value: 7},
		{Name: m.name + "_seconds", Help: "integration histogram", Kind: graft.Histogram, Buckets: []float64{0.1, 1}, BucketCounts: []uint64{2, 1, 0}, Sum: 0.9},
	}
}

// Metrics leave the process as OTLP/HTTP and arrive at a real collector:
// counters without the _total suffix (the OpenTelemetry convention), with
// their labels, and histograms with their buckets.
func TestOTLPMetricsReachARealCollector(t *testing.T) {
	ep := need(t, "GRAFT_IT_OTLP_ENDPOINT")
	if exec.Command("podman", "inspect", "graft-it-otel").Run() != nil {
		t.Skip("container graft-it-otel not running")
	}
	name := "it_metric_" + time.Now().Format("150405")
	var pusher *otel.MetricsPusher
	app, err := graft.New(graft.Name("it-metrics"), graft.Profile("test"), graft.WithLogger(quiet),
		graft.ConfigOverride(map[string]any{"telemetry": map[string]any{"enabled": true, "exporter": "none",
			"metrics_exporter": "otlp", "endpoint": "http://" + ep, "insecure": true, "metrics_interval": "1h"}}),
		otel.Module(),
		graft.NewModule("it", graft.Supply(itMetrics{name}), graft.Invoke(func(p *otel.MetricsPusher, _ itMetrics) { pusher = p })))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())
	if err := pusher.Push(context.Background()); err != nil {
		t.Fatalf("push: %v", err)
	}
	eventually(t, "the collector to log the metrics", 15*time.Second, func() bool {
		out, _ := exec.Command("podman", "logs", "graft-it-otel").CombinedOutput()
		s := string(out)
		return strings.Contains(s, name+"\n") || strings.Contains(s, "Name: "+name) && strings.Contains(s, name+"_seconds") && strings.Contains(s, "/it")
	})
}

// Log records leave the process as OTLP/HTTP and arrive at a real collector
// with their attributes and the trace they were logged in.
func TestOTLPLogsReachARealCollector(t *testing.T) {
	ep := need(t, "GRAFT_IT_OTLP_ENDPOINT")
	if exec.Command("podman", "inspect", "graft-it-otel").Run() != nil {
		t.Skip("container graft-it-otel not running")
	}
	name := "it-logs-" + time.Now().Format("150405.000")
	app, err := graft.New(graft.Name(name), graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{
		"telemetry": map[string]any{"exporter": "none", "logs_exporter": "otlp", "endpoint": "http://" + ep, "insecure": true,
			"batch_timeout": "200ms"}})), otel.Module())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	sctx, span := graft.StartSpan(graft.WithRequestID(ctx, "rid-logs-1"), graft.SpanServer, "it.logs")
	app.Logger().WarnContext(sctx, "payment retried", "order.id", "o-456")
	traceID := graft.TraceID(sctx)
	span.End(nil)
	stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := app.Stop(stopCtx); err != nil { // flushes
		t.Fatalf("flush: %v", err)
	}
	eventually(t, "the collector to log the record", 15*time.Second, func() bool {
		out, _ := exec.Command("podman", "logs", "graft-it-otel").CombinedOutput()
		s := string(out)
		return strings.Contains(s, name) && strings.Contains(s, "payment retried") && strings.Contains(s, "o-456") &&
			strings.Contains(s, "rid-logs-1") && strings.Contains(s, traceID)
	})
}
