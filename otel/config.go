package otel

import "time"

// Config is the "telemetry" configuration section.
//
//	telemetry:
//	  exporter: otlp                       # none | stdout | otlp
//	  endpoint: http://collector:4318      # OTLP/HTTP
//	  sample_ratio: 0.1                    # keep 10% of new traces
//	  logs_exporter: otlp                  # none | stdout | otlp: logs too, with their trace ids
type Config struct {
	// Enabled turns tracing on. When false nothing is installed and every
	// instrumented call stays a no-op.
	Enabled bool `default:"true"`
	// ServiceName overrides the service name (default: the application name).
	ServiceName string `config:"service_name"`
	// Exporter chooses where finished spans go: "none" (spans exist, so trace ids
	// reach logs and propagate to other services, but nothing is exported),
	// "stdout" (for development), or "otlp" (OTLP over HTTP to a collector).
	Exporter string `default:"none" validate:"oneof=none stdout otlp"`
	// Endpoint is the OTLP/HTTP collector, e.g. http://localhost:4318. A path
	// prefix is kept; "/v1/traces" is appended by the exporter.
	Endpoint string
	// Headers are sent with every OTLP request ("key=value", e.g. an API key).
	Headers []string `secret:"true"`
	// Insecure allows an http:// endpoint without TLS (local collectors).
	Insecure bool
	// SampleRatio is the fraction of new traces recorded. A trace that starts
	// elsewhere keeps its caller's decision, so a distributed trace is never
	// half recorded.
	SampleRatio float64 `config:"sample_ratio" default:"1" validate:"min=0,max=1"`
	// MetricsExporter chooses where metrics go: "none", "stdout", or "otlp"
	// (the same endpoint, headers and TLS settings as traces). Metrics come from
	// every component that reports them (HTTP, database pool, caches, jobs,
	// messaging, runtime...), the same ones Prometheus scrapes at /metrics.
	MetricsExporter string `config:"metrics_exporter" default:"none" validate:"oneof=none stdout otlp"`
	// LogsExporter chooses where log records go, in addition to the
	// application's own output: "none", "stdout", or "otlp" (the same
	// endpoint, headers and TLS settings as traces). Records carry their
	// attributes and the trace context they were logged in.
	LogsExporter string `config:"logs_exporter" default:"none" validate:"oneof=none stdout otlp"`
	// LogsLevel is the lowest level exported (debug, info, warn, error). It
	// does not change the level of the application's own output.
	LogsLevel string `config:"logs_level" default:"info" validate:"oneof=debug info warn error DEBUG INFO WARN ERROR"`
	// MetricsInterval is how often metrics are pushed.
	MetricsInterval time.Duration `config:"metrics_interval" default:"30s" validate:"min=1s"`
	// BatchTimeout is how often buffered spans are flushed to the exporter.
	BatchTimeout time.Duration `config:"batch_timeout" default:"5s" validate:"min=100ms"`
	// ExportTimeout bounds one export call, and the final flush at shutdown.
	ExportTimeout time.Duration `config:"export_timeout" default:"10s" validate:"min=100ms"`
}
