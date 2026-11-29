package actuator

import (
	"runtime"
	"runtime/metrics"
	"time"

	"github.com/Octophyn/graft"
)

// RuntimeMetrics reports Go runtime and process metrics as a graft.MetricsSource
// (Prometheus and OTLP both read it).
type RuntimeMetrics struct{ collect Collector }

// newRuntimeMetrics builds the runtime metrics source.
func newRuntimeMetrics(info graft.Info) *RuntimeMetrics {
	return &RuntimeMetrics{collect: runtimeCollector(info, time.Now())}
}

// Metrics implements graft.MetricsSource.
func (r *RuntimeMetrics) Metrics() []graft.MetricSample { return r.collect() }

// runtimeCollector reports Go runtime and process metrics using
// runtime/metrics, which is cheap (no stop-the-world, unlike ReadMemStats).
func runtimeCollector(info graft.Info, started time.Time) Collector {
	descs := []struct {
		src, name, help string
		kind            graft.MetricKind
	}{
		{"/sched/goroutines:goroutines", "go_goroutines", "Number of goroutines.", graft.Gauge},
		{"/memory/classes/heap/objects:bytes", "go_heap_objects_bytes", "Bytes in live and not-yet-collected heap objects.", graft.Gauge},
		{"/gc/heap/live:bytes", "go_heap_live_bytes", "Heap bytes the last garbage collection found live: the number that grows when something leaks.", graft.Gauge},
		{"/memory/classes/total:bytes", "go_memory_total_bytes", "All memory mapped by the Go runtime.", graft.Gauge},
		{"/gc/cycles/total:gc-cycles", "go_gc_cycles_total", "Completed garbage collection cycles.", graft.Counter},
		{"/gc/heap/allocs:bytes", "go_heap_allocated_bytes_total", "Cumulative bytes allocated on the heap.", graft.Counter},
	}
	samples := make([]metrics.Sample, len(descs))
	for i, d := range descs {
		samples[i].Name = d.src
	}
	return func() []graft.MetricSample {
		metrics.Read(samples)
		out := make([]graft.MetricSample, 0, len(descs)+4)
		for i, d := range descs {
			var v float64
			switch samples[i].Value.Kind() {
			case metrics.KindUint64:
				v = float64(samples[i].Value.Uint64())
			case metrics.KindFloat64:
				v = samples[i].Value.Float64()
			default:
				continue // metric not supported by this Go version
			}
			out = append(out, graft.MetricSample{Name: d.name, Help: d.help, Kind: d.kind, Value: v})
		}
		out = append(out,
			graft.MetricSample{Name: "go_cpus", Help: "CPUs usable by the process.", Kind: graft.Gauge, Value: float64(runtime.GOMAXPROCS(0))},
			graft.MetricSample{Name: "process_uptime_seconds", Help: "Seconds since the application started.", Kind: graft.Gauge, Value: time.Since(started).Seconds()},
			graft.MetricSample{Name: "graft_app_info", Help: "Application metadata; the value is always 1.", Kind: graft.Gauge, Value: 1,
				Labels: map[string]string{"name": info.Name, "version": info.Version, "profile": info.Profile, "go_version": runtime.Version()}},
		)
		return out
	}
}
