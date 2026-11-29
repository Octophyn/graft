package actuator

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Octophyn/graft"
)

// Metrics is a small, dependency-free metrics registry that renders the
// Prometheus text exposition format. Counters, gauges and histograms update
// with atomics; a series without labels (or one you keep a handle to) costs
// no allocation per update.
//
//	orders := m.Counter("orders_created_total", "Orders created.", "channel")
//	orders.With("web").Inc()             // look up once, keep the handle on hot paths
type Metrics struct {
	mu       sync.RWMutex
	families map[string]*family
}

// NewMetrics returns an empty registry.
func NewMetrics() *Metrics { return &Metrics{families: map[string]*family{}} }

type family struct {
	name, help string
	kind       graft.MetricKind // counter | gauge | "histogram"
	labels     []string
	buckets    []float64

	mu     sync.RWMutex
	series map[string]*series
}

type series struct {
	labelValues []string
	value       atomic.Uint64   // float64 bits: counter / gauge
	counts      []atomic.Uint64 // histogram: per-bucket (non-cumulative) counts, +Inf last
	sum         atomic.Uint64   // float64 bits
	count       atomic.Uint64
}

const histogramKind graft.MetricKind = "histogram"

var (
	metricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelName  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// DefBuckets are latency buckets in seconds, suited to HTTP requests.
var DefBuckets = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

func (m *Metrics) family(name, help string, kind graft.MetricKind, buckets []float64, labels []string) *family {
	if !metricName.MatchString(name) {
		panic(fmt.Sprintf("actuator: invalid metric name %q", name))
	}
	for _, l := range labels {
		if !labelName.MatchString(l) || strings.HasPrefix(l, "__") {
			panic(fmt.Sprintf("actuator: invalid label name %q on %s", l, name))
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.families[name]; ok {
		if f.kind != kind || strings.Join(f.labels, ",") != strings.Join(labels, ",") {
			panic(fmt.Sprintf("actuator: metric %s already registered with a different type or labels", name))
		}
		return f
	}
	f := &family{name: name, help: help, kind: kind, labels: labels, buckets: buckets, series: map[string]*series{}}
	m.families[name] = f
	return f
}

func (f *family) with(values []string) *series {
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("actuator: metric %s has %d labels, got %d values", f.name, len(f.labels), len(values)))
	}
	key := strings.Join(values, "\xff")
	f.mu.RLock()
	s := f.series[key]
	f.mu.RUnlock()
	if s != nil {
		return s
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s = f.series[key]; s == nil {
		s = &series{labelValues: append([]string(nil), values...)}
		if f.kind == histogramKind {
			s.counts = make([]atomic.Uint64, len(f.buckets)+1)
		}
		f.series[key] = s
	}
	return s
}

func addFloat(u *atomic.Uint64, d float64) {
	for {
		old := u.Load()
		if u.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+d)) {
			return
		}
	}
}

// ---- counters

// CounterVec is a counter family.
type CounterVec struct{ f *family }

// Counter is one counter series.
type Counter struct{ s *series }

// Counter registers (or returns) a counter family.
func (m *Metrics) Counter(name, help string, labels ...string) *CounterVec {
	return &CounterVec{m.family(name, help, graft.Counter, nil, labels)}
}

// With returns the series for the label values.
func (v *CounterVec) With(values ...string) *Counter { return &Counter{v.f.with(values)} }

// Inc adds 1.
func (c *Counter) Inc() { addFloat(&c.s.value, 1) }

// Add adds v (which must not be negative).
func (c *Counter) Add(v float64) {
	if v < 0 {
		panic("actuator: counters cannot decrease")
	}
	addFloat(&c.s.value, v)
}

// ---- gauges

// GaugeVec is a gauge family.
type GaugeVec struct{ f *family }

// Gauge is one gauge series.
type Gauge struct{ s *series }

// Gauge registers (or returns) a gauge family.
func (m *Metrics) Gauge(name, help string, labels ...string) *GaugeVec {
	return &GaugeVec{m.family(name, help, graft.Gauge, nil, labels)}
}

// With returns the series for the label values.
func (v *GaugeVec) With(values ...string) *Gauge { return &Gauge{v.f.with(values)} }

// Set sets the gauge.
func (g *Gauge) Set(v float64) { g.s.value.Store(math.Float64bits(v)) }

// Add adds v (which may be negative) to the gauge.
func (g *Gauge) Add(v float64) { addFloat(&g.s.value, v) }

// Inc adds one.
func (g *Gauge) Inc() { addFloat(&g.s.value, 1) }

// Dec subtracts one.
func (g *Gauge) Dec() { addFloat(&g.s.value, -1) }

// ---- histograms

// HistogramVec is a histogram family.
type HistogramVec struct{ f *family }

// Histogram is one histogram series.
type Histogram struct {
	s       *series
	buckets []float64
}

// Histogram registers (or returns) a histogram family. Buckets must be
// ascending; nil means DefBuckets.
func (m *Metrics) Histogram(name, help string, buckets []float64, labels ...string) *HistogramVec {
	if buckets == nil {
		buckets = DefBuckets
	}
	if !sort.Float64sAreSorted(buckets) {
		panic("actuator: histogram buckets must be ascending")
	}
	return &HistogramVec{m.family(name, help, histogramKind, buckets, labels)}
}

// With returns the series for the label values.
func (v *HistogramVec) With(values ...string) *Histogram {
	return &Histogram{s: v.f.with(values), buckets: v.f.buckets}
}

// Observe records one value.
func (h *Histogram) Observe(v float64) {
	i := sort.SearchFloat64s(h.buckets, v) // first bucket with bound >= v
	h.s.counts[i].Add(1)
	addFloat(&h.s.sum, v)
	h.s.count.Add(1)
}

// ---- exposition

// Collector reports samples at scrape time.
type Collector func() []graft.MetricSample

// WriteText renders every registered metric plus the collected samples in the
// Prometheus text exposition format (version 0.0.4).
func (m *Metrics) WriteText(w io.Writer, collectors ...Collector) error {
	m.mu.RLock()
	fams := make([]*family, 0, len(m.families))
	for _, f := range m.families {
		fams = append(fams, f)
	}
	m.mu.RUnlock()
	sort.Slice(fams, func(i, j int) bool { return fams[i].name < fams[j].name })

	var sb strings.Builder
	for _, f := range fams {
		f.mu.RLock()
		keys := make([]string, 0, len(f.series))
		for k := range f.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		header(&sb, f.name, f.help, string(f.kind))
		for _, k := range keys {
			s := f.series[k]
			if f.kind == histogramKind {
				var cum uint64
				for i, b := range f.buckets {
					cum += s.counts[i].Load()
					line(&sb, f.name+"_bucket", f.labels, s.labelValues, "le", formatFloat(b), float64(cum))
				}
				cum += s.counts[len(f.buckets)].Load()
				line(&sb, f.name+"_bucket", f.labels, s.labelValues, "le", "+Inf", float64(cum))
				line(&sb, f.name+"_sum", f.labels, s.labelValues, "", "", math.Float64frombits(s.sum.Load()))
				line(&sb, f.name+"_count", f.labels, s.labelValues, "", "", float64(s.count.Load()))
				continue
			}
			line(&sb, f.name, f.labels, s.labelValues, "", "", math.Float64frombits(s.value.Load()))
		}
		f.mu.RUnlock()
	}

	// Collected samples (runtime, database pool, ...), grouped by family.
	byName := map[string][]graft.MetricSample{}
	var order []string
	for _, c := range collectors {
		for _, s := range c() {
			if _, ok := byName[s.Name]; !ok {
				order = append(order, s.Name)
			}
			byName[s.Name] = append(byName[s.Name], s)
		}
	}
	sort.Strings(order)
	for _, name := range order {
		samples := byName[name]
		header(&sb, name, samples[0].Help, string(samples[0].Kind))
		for _, s := range samples {
			if s.Kind == graft.Histogram {
				writeHistogramSample(&sb, name, s)
				continue
			}
			names := make([]string, 0, len(s.Labels))
			for k := range s.Labels {
				names = append(names, k)
			}
			sort.Strings(names)
			vals := make([]string, len(names))
			for i, k := range names {
				vals[i] = s.Labels[k]
			}
			line(&sb, name, names, vals, "", "", s.Value)
		}
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

func header(sb *strings.Builder, name, help, kind string) {
	if help != "" {
		sb.WriteString("# HELP " + name + " " + strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(help) + "\n")
	}
	sb.WriteString("# TYPE " + name + " " + kind + "\n")
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func line(sb *strings.Builder, name string, labels, values []string, extraName, extraValue string, v float64) {
	sb.WriteString(name)
	if len(labels) > 0 || extraName != "" {
		sb.WriteByte('{')
		for i, l := range labels {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(l + `="` + labelEscaper.Replace(values[i]) + `"`)
		}
		if extraName != "" {
			if len(labels) > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(extraName + `="` + extraValue + `"`)
		}
		sb.WriteByte('}')
	}
	sb.WriteByte(' ')
	sb.WriteString(formatFloat(v))
	sb.WriteByte('\n')
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func writeHistogramSample(sb *strings.Builder, name string, s graft.MetricSample) {
	names := make([]string, 0, len(s.Labels))
	for k := range s.Labels {
		names = append(names, k)
	}
	sort.Strings(names)
	vals := make([]string, len(names))
	for i, k := range names {
		vals[i] = s.Labels[k]
	}
	var cum uint64
	for i, b := range s.Buckets {
		if i < len(s.BucketCounts) {
			cum += s.BucketCounts[i]
		}
		line(sb, name+"_bucket", names, vals, "le", formatFloat(b), float64(cum))
	}
	if len(s.BucketCounts) > len(s.Buckets) {
		cum += s.BucketCounts[len(s.Buckets)]
	}
	line(sb, name+"_bucket", names, vals, "le", "+Inf", float64(cum))
	line(sb, name+"_sum", names, vals, "", "", s.Sum)
	line(sb, name+"_count", names, vals, "", "", float64(s.Count))
}

// Metrics implements graft.MetricsSource: a snapshot of every registered counter,
// gauge and histogram, so exporters other than Prometheus text (OTLP) read the
// same data.
func (m *Metrics) Metrics() []graft.MetricSample {
	m.mu.RLock()
	fams := make([]*family, 0, len(m.families))
	for _, f := range m.families {
		fams = append(fams, f)
	}
	m.mu.RUnlock()
	sort.Slice(fams, func(i, j int) bool { return fams[i].name < fams[j].name })
	var out []graft.MetricSample
	for _, f := range fams {
		f.mu.RLock()
		keys := make([]string, 0, len(f.series))
		for k := range f.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := f.series[k]
			labels := make(map[string]string, len(f.labels))
			for i, l := range f.labels {
				labels[l] = s.labelValues[i]
			}
			sample := graft.MetricSample{Name: f.name, Help: f.help, Kind: f.kind, Labels: labels}
			if f.kind == histogramKind {
				sample.Kind = graft.Histogram
				sample.Buckets = append([]float64(nil), f.buckets...)
				sample.BucketCounts = make([]uint64, len(s.counts))
				for i := range s.counts {
					sample.BucketCounts[i] = s.counts[i].Load()
				}
				sample.Sum, sample.Count = math.Float64frombits(s.sum.Load()), s.count.Load()
			} else {
				sample.Value = math.Float64frombits(s.value.Load())
			}
			out = append(out, sample)
		}
		f.mu.RUnlock()
	}
	return out
}
