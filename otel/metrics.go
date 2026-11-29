package otel

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutmetric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/Octophyn/graft"
)

// MetricsPusher pushes the application's metrics to an OpenTelemetry backend on
// an interval. It reads every component that implements graft.MetricsSource
// (the same data Prometheus scrapes at /metrics): HTTP server and client
// metrics, the database pool, caches, jobs, messaging, the Go runtime.
//
// Values are cumulative since process start, as Prometheus counters are, so a
// missed push loses nothing. Counter names lose their "_total" suffix (the
// OpenTelemetry convention; Prometheus-compatible backends add it back).
type MetricsPusher struct {
	cfg   Config
	app   *graft.App
	exp   sdkmetric.Exporter
	res   *resource.Resource
	log   *slog.Logger
	start time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

// NewMetricsPusher builds the pusher; it does nothing until Start.
func NewMetricsPusher(cfg Config, info graft.Info, app *graft.App, log *slog.Logger, opts ...Option) (*MetricsPusher, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	p := &MetricsPusher{cfg: cfg, app: app, log: log, start: time.Now()}
	if !cfg.Enabled {
		return p, nil
	}
	exp := o.metricExporter
	if exp == nil {
		var err error
		if exp, err = newMetricExporter(cfg); err != nil {
			return nil, err
		}
	}
	if exp == nil {
		return p, nil
	}
	res, err := newResource(cfg, info)
	if err != nil {
		return nil, err
	}
	p.exp, p.res = exp, res
	return p, nil
}

func newMetricExporter(cfg Config) (sdkmetric.Exporter, error) {
	switch cfg.MetricsExporter {
	case "none", "":
		return nil, nil
	case "stdout":
		return stdoutmetric.New(stdoutmetric.WithWriter(os.Stdout))
	case "otlp":
		full, err := signalURL(cfg, "metrics")
		if err != nil {
			return nil, err
		}
		o := []otlpmetrichttp.Option{otlpmetrichttp.WithEndpointURL(full), otlpmetrichttp.WithTimeout(cfg.ExportTimeout)}
		h, err := parseHeaders(cfg.Headers)
		if err != nil {
			return nil, err
		}
		if len(h) > 0 {
			o = append(o, otlpmetrichttp.WithHeaders(h))
		}
		return otlpmetrichttp.New(context.Background(), o...)
	}
	return nil, fmt.Errorf("telemetry: unknown metrics exporter %q", cfg.MetricsExporter)
}

// Start begins the push loop.
func (p *MetricsPusher) Start(context.Context) error {
	if p.exp == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel, p.done = cancel, make(chan struct{})
	go func() {
		defer close(p.done)
		t := time.NewTicker(p.cfg.MetricsInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				p.push(ctx)
			}
		}
	}()
	p.log.Info("metrics export enabled", "exporter", p.cfg.MetricsExporter, "interval", p.cfg.MetricsInterval)
	return nil
}

// Stop does a final push, so the last interval's metrics are not lost, and
// closes the exporter.
func (p *MetricsPusher) Stop(ctx context.Context) error {
	if p.exp == nil {
		return nil
	}
	p.cancel()
	<-p.done
	p.push(ctx)
	return p.exp.Shutdown(ctx)
}

// Push exports the current metrics once (also used by Stop and tests).
func (p *MetricsPusher) Push(ctx context.Context) error {
	if p.exp == nil {
		return nil
	}
	return p.exp.Export(ctx, p.collect(time.Now()))
}

func (p *MetricsPusher) push(ctx context.Context) {
	if err := p.Push(ctx); err != nil && ctx.Err() == nil {
		p.log.Warn("exporting metrics failed", "error", err)
	}
}

func (p *MetricsPusher) collect(now time.Time) *metricdata.ResourceMetrics {
	var samples []graft.MetricSample
	for _, inst := range p.app.Container().Instances() {
		if src, ok := inst.(graft.MetricsSource); ok {
			samples = append(samples, src.Metrics()...)
		}
	}
	return convert(samples, p.res, p.start, now)
}

// convert turns Graft samples into OpenTelemetry metric data.
func convert(samples []graft.MetricSample, res *resource.Resource, start, now time.Time) *metricdata.ResourceMetrics {
	type family struct {
		name, help string
		kind       graft.MetricKind
		samples    []graft.MetricSample
	}
	byName := map[string]*family{}
	var order []string
	for _, s := range samples {
		f := byName[s.Name]
		if f == nil {
			f = &family{name: s.Name, help: s.Help, kind: s.Kind}
			byName[s.Name] = f
			order = append(order, s.Name)
		}
		if s.Kind == f.kind { // one metric name has one type; drop a conflicting duplicate
			f.samples = append(f.samples, s)
		}
	}
	sort.Strings(order)

	var metrics []metricdata.Metrics
	for _, name := range order {
		f := byName[name]
		m := metricdata.Metrics{Name: name, Description: f.help}
		switch f.kind {
		case graft.Counter:
			m.Name = strings.TrimSuffix(name, "_total")
			dps := make([]metricdata.DataPoint[float64], len(f.samples))
			for i, s := range f.samples {
				dps[i] = metricdata.DataPoint[float64]{Attributes: attrs(s.Labels), StartTime: start, Time: now, Value: s.Value}
			}
			m.Data = metricdata.Sum[float64]{DataPoints: dps, Temporality: metricdata.CumulativeTemporality, IsMonotonic: true}
		case graft.Gauge:
			dps := make([]metricdata.DataPoint[float64], len(f.samples))
			for i, s := range f.samples {
				dps[i] = metricdata.DataPoint[float64]{Attributes: attrs(s.Labels), StartTime: start, Time: now, Value: s.Value}
			}
			m.Data = metricdata.Gauge[float64]{DataPoints: dps}
		case graft.Histogram:
			dps := make([]metricdata.HistogramDataPoint[float64], len(f.samples))
			for i, s := range f.samples {
				counts := s.BucketCounts
				if len(counts) != len(s.Buckets)+1 { // keep the invariant exporters rely on
					counts = append(append([]uint64(nil), counts...), make([]uint64, len(s.Buckets)+1)...)[:len(s.Buckets)+1]
				}
				dps[i] = metricdata.HistogramDataPoint[float64]{Attributes: attrs(s.Labels), StartTime: start, Time: now,
					Count: s.Count, Sum: s.Sum, Bounds: s.Buckets, BucketCounts: counts}
			}
			m.Data = metricdata.Histogram[float64]{DataPoints: dps, Temporality: metricdata.CumulativeTemporality}
		default:
			continue
		}
		metrics = append(metrics, m)
	}
	return &metricdata.ResourceMetrics{Resource: res, ScopeMetrics: []metricdata.ScopeMetrics{{
		Scope: instrumentationScope(), Metrics: metrics}}}
}

func attrs(labels map[string]string) attribute.Set {
	kvs := make([]attribute.KeyValue, 0, len(labels))
	for k, v := range labels {
		kvs = append(kvs, attribute.String(k, v))
	}
	return attribute.NewSet(kvs...)
}
