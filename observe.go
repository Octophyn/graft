package graft

import (
	"context"
	"log/slog"
)

// HealthChecker is implemented by components that can report their own
// health (a database pinging its server, a broker connection...). The actuator
// discovers every such component in the container, with no registration, and
// includes it in readiness.
type HealthChecker interface {
	HealthName() string
	HealthCheck(ctx context.Context) error
}

// MetricKind is the Prometheus metric type of a sample.
type MetricKind string

// The kinds of metric a MetricSample can be.
const (
	Gauge     MetricKind = "gauge"
	Counter   MetricKind = "counter"
	Histogram MetricKind = "histogram"
)

// MetricSample is one point-in-time metric value reported by a component.
type MetricSample struct {
	Name   string
	Help   string
	Kind   MetricKind
	Labels map[string]string
	Value  float64 // gauge and counter

	// Histogram samples (Kind == Histogram) carry the distribution instead of
	// Value: Buckets are the ascending upper bounds, BucketCounts has one more
	// entry than Buckets (the last is the overflow bucket) and counts the
	// observations in each bucket, not cumulatively. All values are cumulative
	// since process start.
	Buckets      []float64
	BucketCounts []uint64
	Sum          float64
	Count        uint64
}

// MetricsSource is implemented by components that expose metrics. The
// actuator polls every such component at scrape time.
type MetricsSource interface {
	Metrics() []MetricSample
}

// LogLevel returns the level variable behind the default logger, so the log
// level can be changed at runtime. It is nil when a custom logger was given
// with WithLogger.
func (a *App) LogLevel() *slog.LevelVar { return a.logLevel }
