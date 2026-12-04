// Package otel connects Graft's tracing hook to OpenTelemetry. Install
// otel.Module() first in your application: every request, SQL statement, job
// and message is then traced, spans are exported over OTLP (or to stdout), the
// W3C trace context is propagated across HTTP, jobs and messages, and logs and
// error responses carry the trace id.
package otel

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/Octophyn/graft"
)

// Option customises the telemetry module.
type Option func(*options)

type options struct {
	processors     []sdktrace.SpanProcessor
	metricExporter sdkmetric.Exporter
	logExporter    sdklog.Exporter
}

// WithMetricExporter replaces the configured metrics exporter (tests, custom backends).
func WithMetricExporter(e sdkmetric.Exporter) Option {
	return func(o *options) { o.metricExporter = e }
}

// WithSpanProcessor adds a span processor, for tests (a synchronous processor
// around an in-memory exporter) or custom pipelines.
func WithSpanProcessor(p sdktrace.SpanProcessor) Option {
	return func(o *options) { o.processors = append(o.processors, p) }
}

// Module provides Config (section "telemetry") and the *Telemetry component.
// Register it before everything else: components start in registration order,
// so tracing is on before the first request or job.
func Module(opts ...Option) graft.Module {
	return graft.NewModule("telemetry",
		graft.ProvideConfig[Config]("telemetry"),
		graft.Provide(
			func(cfg Config, info graft.Info, log *slog.Logger) (*Telemetry, error) {
				return New(cfg, info, log, opts...)
			},
			func(cfg Config, info graft.Info, app *graft.App, log *slog.Logger) (*MetricsPusher, error) {
				return NewMetricsPusher(cfg, info, app, log, opts...)
			},
			func(cfg Config, info graft.Info, app *graft.App) (*LogExporter, error) {
				return NewLogExporter(cfg, info, app, opts...)
			},
		),
	)
}

// Telemetry owns the tracer provider. Start installs the tracer; Stop flushes
// buffered spans and removes it.
type Telemetry struct {
	cfg      Config
	provider *sdktrace.TracerProvider
	tracer   *tracer
	log      *slog.Logger
}

// New builds the provider from configuration. It does not install anything
// until Start.
func New(cfg Config, info graft.Info, log *slog.Logger, opts ...Option) (*Telemetry, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	t := &Telemetry{cfg: cfg, log: log}
	if !cfg.Enabled {
		return t, nil
	}
	exp, err := newExporter(cfg)
	if err != nil {
		return nil, err
	}
	res, err := newResource(cfg, info)
	if err != nil {
		return nil, err
	}
	pOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		// Honour the caller's decision for continued traces, sample new ones at the configured ratio.
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
	}
	if exp != nil {
		pOpts = append(pOpts, sdktrace.WithBatcher(exp,
			sdktrace.WithBatchTimeout(cfg.BatchTimeout), sdktrace.WithExportTimeout(cfg.ExportTimeout)))
	}
	for _, p := range o.processors {
		pOpts = append(pOpts, sdktrace.WithSpanProcessor(p))
	}
	t.provider = sdktrace.NewTracerProvider(pOpts...)
	t.tracer = &tracer{
		tr:   t.provider.Tracer("github.com/Octophyn/graft"),
		prop: propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}),
	}
	return t, nil
}

// newResource describes this service on every span and metric.
func newResource(cfg Config, info graft.Info) (*resource.Resource, error) {
	name := cfg.ServiceName
	if name == "" {
		name = info.Name
	}
	return resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", name),
		attribute.String("service.version", info.Version),
		attribute.String("deployment.environment.name", info.Profile),
	))
}

// signalURL turns the configured collector base URL into the URL of one
// signal's endpoint (path "/v1/traces" or "/v1/metrics").
func signalURL(cfg Config, signal string) (string, error) {
	if cfg.Endpoint == "" {
		return "", fmt.Errorf("telemetry: exporting %s over otlp needs telemetry.endpoint (for example http://localhost:4318)", signal)
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("telemetry: telemetry.endpoint %q must be an http:// or https:// URL", cfg.Endpoint)
	}
	if u.Scheme == "http" && !cfg.Insecure {
		return "", fmt.Errorf("telemetry: telemetry.endpoint uses http://; set telemetry.insecure: true to allow an unencrypted collector connection")
	}
	full := strings.TrimRight(cfg.Endpoint, "/")
	suffix := "/v1/" + signal
	if !strings.HasSuffix(full, suffix) {
		full += suffix
	}
	return full, nil
}

func newExporter(cfg Config) (sdktrace.SpanExporter, error) {
	switch cfg.Exporter {
	case "none", "":
		return nil, nil
	case "stdout":
		return stdouttrace.New(stdouttrace.WithWriter(os.Stdout))
	case "otlp":
		full, err := signalURL(cfg, "traces")
		if err != nil {
			return nil, err
		}
		o := []otlptracehttp.Option{otlptracehttp.WithEndpointURL(full), otlptracehttp.WithTimeout(cfg.ExportTimeout)}
		h, err := parseHeaders(cfg.Headers)
		if err != nil {
			return nil, err
		}
		if len(h) > 0 {
			o = append(o, otlptracehttp.WithHeaders(h))
		}
		return otlptracehttp.New(context.Background(), o...)
	}
	return nil, fmt.Errorf("telemetry: unknown exporter %q", cfg.Exporter)
}

// parseHeaders reads telemetry.headers ("key=value" each). An entry in another
// form is an error: dropping it would send exports without, say, their API
// key, and the collector's refusal would not say why.
func parseHeaders(kv []string) (map[string]string, error) {
	out := map[string]string{}
	for i, s := range kv {
		k, v, ok := strings.Cut(s, "=")
		if k = strings.TrimSpace(k); !ok || k == "" || strings.ContainsAny(k, " :") {
			return nil, fmt.Errorf("telemetry: telemetry.headers[%d] must be key=value (for example api-key=secret)", i) // the value is a secret: not echoed
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

// Start installs the tracer.
func (t *Telemetry) Start(context.Context) error {
	if t.tracer == nil {
		return nil
	}
	graft.SetTracer(t.tracer)
	t.log.Info("tracing enabled", "exporter", t.cfg.Exporter, "sample_ratio", t.cfg.SampleRatio)
	return nil
}

// Stop removes the tracer and flushes buffered spans (bounded by ctx and the
// export timeout).
func (t *Telemetry) Stop(ctx context.Context) error {
	if t.provider == nil {
		return nil
	}
	graft.SetTracer(nil)
	return t.provider.Shutdown(ctx)
}
