package otel

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdoutlog"
	sdklog "go.opentelemetry.io/otel/sdk/log"

	"github.com/Octophyn/graft"
)

// WithLogExporter replaces the configured logs exporter (tests, custom backends).
func WithLogExporter(e sdklog.Exporter) Option {
	return func(o *options) { o.logExporter = e }
}

// LogExporter sends the application's log records to OpenTelemetry
// (telemetry.logs_exporter), next to its usual output. Each record keeps its
// attributes (request_id, trace_id, tenant...), and its trace context links
// it to the span it was logged in. Records are batched and exported in the
// background; when the collector is slow or down, the bounded queue drops
// records rather than blocking the code that logs.
type LogExporter struct {
	app      *graft.App
	level    slog.Level
	exporter sdklog.Exporter
	cfg      Config
	info     graft.Info
	provider *sdklog.LoggerProvider
	remove   func()
}

// NewLogExporter builds the exporter from configuration; nothing is exported
// until Start.
//
// Experimental: the parameters follow what the module wires together and may change in a minor release; use Module.
func NewLogExporter(cfg Config, info graft.Info, app *graft.App, opts ...Option) (*LogExporter, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	e := &LogExporter{app: app, cfg: cfg, info: info, exporter: o.logExporter}
	if err := e.level.UnmarshalText([]byte(cfg.LogsLevel)); err != nil {
		return nil, fmt.Errorf("telemetry: telemetry.logs_level %q: use debug, info, warn or error", cfg.LogsLevel)
	}
	if e.exporter == nil && cfg.Enabled {
		exp, err := newLogExporter(cfg)
		if err != nil {
			return nil, err
		}
		e.exporter = exp
	}
	return e, nil
}

func newLogExporter(cfg Config) (sdklog.Exporter, error) {
	switch cfg.LogsExporter {
	case "none", "":
		return nil, nil
	case "stdout":
		return stdoutlog.New(stdoutlog.WithWriter(os.Stdout))
	case "otlp":
		full, err := signalURL(cfg, "logs")
		if err != nil {
			return nil, err
		}
		o := []otlploghttp.Option{otlploghttp.WithEndpointURL(full), otlploghttp.WithTimeout(cfg.ExportTimeout)}
		h, err := parseHeaders(cfg.Headers)
		if err != nil {
			return nil, err
		}
		if len(h) > 0 {
			o = append(o, otlploghttp.WithHeaders(h))
		}
		return otlploghttp.New(context.Background(), o...)
	}
	return nil, fmt.Errorf("telemetry: unknown logs exporter %q", cfg.LogsExporter)
}

// Start begins exporting: every record the application logs at
// telemetry.logs_level or above is also sent to the exporter.
func (e *LogExporter) Start(context.Context) error {
	if e.exporter == nil {
		return nil
	}
	res, err := newResource(e.cfg, e.info)
	if err != nil {
		return err
	}
	e.provider = sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewBatchProcessor(e.exporter,
		sdklog.WithExportInterval(e.cfg.BatchTimeout), sdklog.WithExportTimeout(e.cfg.ExportTimeout))))
	h := otelslog.NewHandler("github.com/Octophyn/graft", otelslog.WithLoggerProvider(e.provider))
	e.remove = e.app.AddLogHandler(levelHandler{Handler: h, min: e.level})
	return nil
}

// Stop stops exporting and flushes what is buffered (bounded by
// telemetry.export_timeout and ctx).
func (e *LogExporter) Stop(ctx context.Context) error {
	if e.remove != nil {
		e.remove()
	}
	if e.provider == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, e.cfg.ExportTimeout)
	defer cancel()
	return e.provider.Shutdown(ctx)
}

// levelHandler lets through the records at min or above.
type levelHandler struct {
	slog.Handler
	min slog.Level
}

func (h levelHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.min && h.Handler.Enabled(ctx, l)
}

func (h levelHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return levelHandler{h.Handler.WithAttrs(a), h.min}
}

func (h levelHandler) WithGroup(n string) slog.Handler {
	return levelHandler{h.Handler.WithGroup(n), h.min}
}
