package otel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/actuator"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

// fakeExporter records what would have been sent to a backend.
type fakeExporter struct {
	mu       sync.Mutex
	exports  []*metricdata.ResourceMetrics
	shutdown bool
}

func (f *fakeExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}
func (f *fakeExporter) Aggregation(sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.AggregationDefault{}
}
func (f *fakeExporter) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	f.mu.Lock()
	f.exports = append(f.exports, rm)
	f.mu.Unlock()
	return nil
}
func (f *fakeExporter) ForceFlush(context.Context) error { return nil }
func (f *fakeExporter) Shutdown(context.Context) error {
	f.mu.Lock()
	f.shutdown = true
	f.mu.Unlock()
	return nil
}
func (f *fakeExporter) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.exports) }
func (f *fakeExporter) last() *metricdata.ResourceMetrics {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.exports) == 0 {
		return nil
	}
	return f.exports[len(f.exports)-1]
}

func find(rm *metricdata.ResourceMetrics, name string) (metricdata.Metrics, bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	return metricdata.Metrics{}, false
}

func setAttr(set attribute.Set, key string) string {
	v, _ := set.Value(attribute.Key(key))
	return v.AsString()
}

func TestSamplesConvertToOpenTelemetryMetrics(t *testing.T) {
	res, _ := newResource(Config{ServiceName: "orders"}, graft.Info{Name: "x", Version: "2", Profile: "prod"})
	start := time.Now().Add(-time.Hour)
	now := time.Now()
	rm := convert([]graft.MetricSample{
		{Name: "orders_total", Help: "Orders.", Kind: graft.Counter, Labels: map[string]string{"channel": "web"}, Value: 7},
		{Name: "orders_total", Kind: graft.Counter, Labels: map[string]string{"channel": "app"}, Value: 2},
		{Name: "queue_depth", Help: "Depth.", Kind: graft.Gauge, Labels: map[string]string{"state": "pending"}, Value: 12},
		{Name: "latency_seconds", Help: "Latency.", Kind: graft.Histogram, Labels: map[string]string{"op": "get"},
			Buckets: []float64{0.1, 1}, BucketCounts: []uint64{4, 3, 1}, Sum: 6.5, Count: 8},
		{Name: "weird", Kind: graft.Gauge, Value: 1},
		{Name: "weird", Kind: graft.Counter, Value: 99}, // same name, different type: dropped
	}, res, start, now)

	if v, _ := rm.Resource.Set().Value("service.name"); v.AsString() != "orders" {
		t.Fatalf("the resource identifies the service: %v", rm.Resource)
	}

	sum, ok := find(rm, "orders") // "_total" is dropped: the OpenTelemetry naming convention
	if !ok {
		t.Fatalf("%+v", rm.ScopeMetrics)
	}
	s := sum.Data.(metricdata.Sum[float64])
	if !s.IsMonotonic || s.Temporality != metricdata.CumulativeTemporality || len(s.DataPoints) != 2 || sum.Description != "Orders." {
		t.Fatalf("%+v", s)
	}
	got := map[string]float64{}
	for _, dp := range s.DataPoints {
		got[setAttr(dp.Attributes, "channel")] = dp.Value
		if !dp.StartTime.Equal(start) || !dp.Time.Equal(now) {
			t.Fatal("cumulative points start at process start")
		}
	}
	if got["web"] != 7 || got["app"] != 2 {
		t.Fatalf("labels become attributes: %v", got)
	}

	g, _ := find(rm, "queue_depth")
	if dp := g.Data.(metricdata.Gauge[float64]).DataPoints[0]; dp.Value != 12 || setAttr(dp.Attributes, "state") != "pending" {
		t.Fatalf("%+v", dp)
	}

	h, _ := find(rm, "latency_seconds")
	hd := h.Data.(metricdata.Histogram[float64])
	dp := hd.DataPoints[0]
	if hd.Temporality != metricdata.CumulativeTemporality || fmt.Sprint(dp.Bounds) != "[0.1 1]" || fmt.Sprint(dp.BucketCounts) != "[4 3 1]" || dp.Count != 8 || dp.Sum != 6.5 {
		t.Fatalf("a histogram keeps its distribution: %+v", dp)
	}

	w, _ := find(rm, "weird")
	if _, isGauge := w.Data.(metricdata.Gauge[float64]); !isGauge {
		t.Fatal("the first type seen for a name wins")
	}
}

func TestMalformedHistogramBucketsAreNormalised(t *testing.T) {
	rm := convert([]graft.MetricSample{{Name: "h", Kind: graft.Histogram, Buckets: []float64{1, 2}, BucketCounts: []uint64{5}, Count: 5}}, nil, time.Now(), time.Now())
	h, _ := find(rm, "h")
	if dp := h.Data.(metricdata.Histogram[float64]).DataPoints[0]; len(dp.BucketCounts) != 3 {
		t.Fatalf("exporters require len(bounds)+1 counts: %v", dp.BucketCounts)
	}
}

// pusherApp builds an application with the actuator (which owns the registry)
// and the telemetry module exporting metrics to fe.
func pusherApp(t *testing.T, fe *fakeExporter, mod func(map[string]any)) *graft.App {
	t.Helper()
	tel := map[string]any{"metrics_exporter": "stdout", "metrics_interval": "1s"} // replaced by the fake
	if mod != nil {
		mod(tel)
	}
	app, err := graft.New(graft.WithLogger(quiet), graft.Profile("dev"), graft.Name("orders"), graft.Version("1.0"),
		graft.WithConfig(config.FromMap(map[string]any{"telemetry": tel, "server": map[string]any{"port": 0}})),
		Module(WithMetricExporter(fe)), web.Module(), actuator.Module())
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestApplicationMetricsAreExportedFromEverySource(t *testing.T) {
	fe := &fakeExporter{}
	app := pusherApp(t, fe, nil)
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())

	var m *actuator.Metrics
	var p *MetricsPusher
	if err := app.Container().Invoke(func(x *actuator.Metrics, y *MetricsPusher) { m, p = x, y }); err != nil {
		t.Fatal(err)
	}
	m.Counter("orders_created_total", "Orders.", "channel").With("web").Add(3)
	h := m.Histogram("checkout_seconds", "Checkout latency.", []float64{0.1, 1}).With()
	h.Observe(0.05)
	h.Observe(0.5)
	if err := p.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	rm := fe.last()
	if rm == nil {
		t.Fatal("nothing exported")
	}
	for _, name := range []string{"orders_created", "checkout_seconds", "go_goroutines", "process_uptime_seconds", "graft_app_info"} {
		if _, ok := find(rm, name); !ok {
			t.Errorf("metric %q missing: the registry, the runtime collector and the app info must all be exported", name)
		}
	}
	hist, _ := find(rm, "checkout_seconds")
	if dp := hist.Data.(metricdata.Histogram[float64]).DataPoints[0]; dp.Count != 2 || fmt.Sprint(dp.BucketCounts) != "[1 1 0]" {
		t.Fatalf("%+v", dp)
	}
	if v, _ := rm.Resource.Set().Value("service.name"); v.AsString() != "orders" {
		t.Fatalf("%v", rm.Resource)
	}
}

func TestMetricsArePushedOnAnIntervalAndFlushedAtStop(t *testing.T) {
	fe := &fakeExporter{}
	cfg := Config{Enabled: true, MetricsExporter: "stdout", MetricsInterval: 25 * time.Millisecond}
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{})), Module(WithMetricExporter(fe)))
	if err != nil {
		t.Fatal(err)
	}
	var p *MetricsPusher
	_ = app.Container().Invoke(func(x *MetricsPusher) { p = x })
	p.cfg.MetricsInterval = cfg.MetricsInterval // the interval is validated >= 1s from config; tests shorten it
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for fe.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fe.count() < 3 {
		t.Fatalf("expected periodic pushes, got %d", fe.count())
	}
	before := fe.count()
	if err := app.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fe.count() <= before || !fe.shutdown {
		t.Fatal("Stop pushes one last time (so the final interval is not lost) and closes the exporter")
	}
	n := fe.count()
	time.Sleep(100 * time.Millisecond)
	if fe.count() != n {
		t.Fatal("no pushes after Stop")
	}
}

func TestMetricsExportOffByDefault(t *testing.T) {
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{})), Module())
	if err != nil {
		t.Fatal(err)
	}
	var p *MetricsPusher
	_ = app.Container().Invoke(func(x *MetricsPusher) { p = x })
	if p.exp != nil {
		t.Fatal("telemetry.metrics_exporter defaults to none")
	}
	if err := p.Push(context.Background()); err != nil {
		t.Fatalf("pushing with no exporter is a no-op: %v", err)
	}
}

func TestOTLPMetricsReachTheCollector(t *testing.T) {
	var mu sync.Mutex
	var path, ctype, auth string
	var size int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		path, ctype, auth, size = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Authorization"), len(b)
		mu.Unlock()
	}))
	defer srv.Close()
	c := Config{Enabled: true, MetricsExporter: "otlp", Endpoint: srv.URL + "/otel", Insecure: true, Headers: []string{"Authorization=Bearer k"},
		MetricsInterval: time.Minute, ExportTimeout: 5 * time.Second}
	app, _ := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{})), web.Module(), actuator.Module())
	p, err := NewMetricsPusher(c, graft.Info{Name: "x"}, app, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if path != "/otel/v1/metrics" || ctype != "application/x-protobuf" || auth != "Bearer k" || size == 0 {
		t.Fatalf("path=%q type=%q auth=%q size=%d", path, ctype, auth, size)
	}
}

func TestMetricsExporterConfigurationIsValidated(t *testing.T) {
	info := graft.Info{Name: "x"}
	app, _ := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{})))
	for name, c := range map[string]struct {
		mod  func(*Config)
		want string
	}{
		"otlp needs an endpoint":   {func(c *Config) { c.MetricsExporter = "otlp" }, "needs telemetry.endpoint"},
		"plain http needs consent": {func(c *Config) { c.MetricsExporter, c.Endpoint = "otlp", "http://c:4318" }, "telemetry.insecure"},
	} {
		t.Run(name, func(t *testing.T) {
			cc := Config{Enabled: true, MetricsInterval: time.Second, ExportTimeout: time.Second}
			c.mod(&cc)
			if _, err := NewMetricsPusher(cc, info, app, quiet); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
	bad := config.FromMap(map[string]any{"telemetry": map[string]any{"metrics_exporter": "statsd", "metrics_interval": "10ms"}})
	_, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(bad), Module())
	if err == nil || !strings.Contains(err.Error(), "telemetry.metrics_exporter") || !strings.Contains(err.Error(), "telemetry.metrics_interval") {
		t.Fatalf("%v", err)
	}
}
