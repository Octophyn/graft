package rpc

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/Octophyn/graft"
)

var latencyBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Metrics counts calls for /metrics (it is a graft.MetricsSource).
type Metrics struct {
	mu       sync.Mutex
	started_ map[[2]string]uint64
	handled  map[[3]string]uint64
	hist     map[[2]string]*hist
	inflight map[[2]string]int
}

type hist struct {
	counts []uint64
	sum    float64
	n      uint64
}

func newMetrics() *Metrics {
	return &Metrics{started_: map[[2]string]uint64{}, handled: map[[3]string]uint64{}, hist: map[[2]string]*hist{}, inflight: map[[2]string]int{}}
}

func (m *Metrics) started(svc, method string) {
	m.mu.Lock()
	k := [2]string{svc, method}
	m.started_[k]++
	m.inflight[k]++
	m.mu.Unlock()
}

func (m *Metrics) finished(svc, method string, code codes.Code, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{svc, method}
	m.inflight[k]--
	m.handled[[3]string{svc, method, code.String()}]++
	h := m.hist[k]
	if h == nil {
		h = &hist{counts: make([]uint64, len(latencyBuckets)+1)}
		m.hist[k] = h
	}
	sec := d.Seconds()
	i := sort.SearchFloat64s(latencyBuckets, sec)
	h.counts[i]++
	h.sum += sec
	h.n++
}

// Metrics implements graft.MetricsSource.
func (m *Metrics) Metrics() []graft.MetricSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []graft.MetricSample
	lbl := func(svc, method string) map[string]string { return map[string]string{"service": svc, "method": method} }
	for _, k := range sortedKeys2(m.started_) {
		out = append(out, graft.MetricSample{Name: "rpc_server_started_total", Help: "RPCs started.", Kind: graft.Counter, Labels: lbl(k[0], k[1]), Value: float64(m.started_[k])})
	}
	var hk [][3]string
	for k := range m.handled {
		hk = append(hk, k)
	}
	sort.Slice(hk, func(i, j int) bool { return fmt.Sprint(hk[i]) < fmt.Sprint(hk[j]) })
	for _, k := range hk {
		l := lbl(k[0], k[1])
		l["code"] = k[2]
		out = append(out, graft.MetricSample{Name: "rpc_server_handled_total", Help: "RPCs completed, by gRPC status code.", Kind: graft.Counter, Labels: l, Value: float64(m.handled[k])})
	}
	for _, k := range sortedKeys2(m.inflight) {
		out = append(out, graft.MetricSample{Name: "rpc_server_in_flight", Help: "RPCs in progress.", Kind: graft.Gauge, Labels: lbl(k[0], k[1]), Value: float64(m.inflight[k])})
	}
	for _, k := range sortedKeys2(m.hist) {
		h := m.hist[k]
		out = append(out, graft.MetricSample{Name: "rpc_server_handling_seconds", Help: "RPC latency in seconds.", Kind: graft.Histogram, Labels: lbl(k[0], k[1]),
			Buckets: latencyBuckets, BucketCounts: append([]uint64(nil), h.counts...), Sum: h.sum, Count: h.n})
	}
	return out
}

func sortedKeys2[V any](m map[[2]string]V) [][2]string {
	keys := make([][2]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+"/"+keys[i][1] < keys[j][0]+"/"+keys[j][1] })
	return keys
}
