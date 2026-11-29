package jobs

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

type outcome string

const (
	outcomeSucceeded outcome = "succeeded"
	outcomeRetried   outcome = "retried" // an attempt failed and a retry was scheduled
	outcomeDead      outcome = "dead"    // gave up
	outcomeReleased  outcome = "released"
)

// Metrics counts job outcomes per job name and exposes queue depth. The
// actuator discovers it automatically (graft.MetricsSource).
type Metrics struct {
	mu      sync.Mutex
	counts  map[string]map[outcome]uint64
	seconds map[string]float64
	runs    map[string]uint64
	batches map[string]uint64 // finished batches by final status

	q          *Queue
	depthAt    time.Time
	depthCache map[string]int
}

func NewMetrics() *Metrics {
	return &Metrics{counts: map[string]map[outcome]uint64{}, seconds: map[string]float64{}, runs: map[string]uint64{}, batches: map[string]uint64{}}
}

func (m *Metrics) record(job string, o outcome, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts[job] == nil {
		m.counts[job] = map[outcome]uint64{}
	}
	m.counts[job][o]++
	m.seconds[job] += d.Seconds()
	m.runs[job]++
}

// recordBatch counts a finished batch; safe on a nil *Metrics (a Queue built
// without the module).
func (m *Metrics) recordBatch(status string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.batches[status]++
	m.mu.Unlock()
}

// Metrics implements graft.MetricsSource.
func (m *Metrics) Metrics() []graft.MetricSample {
	m.mu.Lock()
	jobs := make([]string, 0, len(m.counts))
	for j := range m.counts {
		jobs = append(jobs, j)
	}
	sort.Strings(jobs)
	var out []graft.MetricSample
	for _, j := range jobs {
		for _, o := range []outcome{outcomeSucceeded, outcomeRetried, outcomeDead, outcomeReleased} {
			out = append(out, graft.MetricSample{Name: "jobs_processed_total", Help: "Job attempts by outcome.", Kind: graft.Counter,
				Labels: map[string]string{"job": j, "outcome": string(o)}, Value: float64(m.counts[j][o])})
		}
		out = append(out,
			graft.MetricSample{Name: "jobs_run_seconds_sum", Help: "Time spent running job attempts.", Kind: graft.Counter, Labels: map[string]string{"job": j}, Value: m.seconds[j]},
			graft.MetricSample{Name: "jobs_run_seconds_count", Help: "Job attempts run.", Kind: graft.Counter, Labels: map[string]string{"job": j}, Value: float64(m.runs[j])})
	}
	for _, st := range []string{BatchDone, BatchFailed, BatchCanceled} {
		out = append(out, graft.MetricSample{Name: "jobs_batches_finished_total", Help: "Batches finished, by final status.", Kind: graft.Counter,
			Labels: map[string]string{"status": st}, Value: float64(m.batches[st])})
	}
	m.mu.Unlock()

	if depth := m.depth(); depth != nil {
		for _, st := range []string{StatePending, StateRunning, StateDead, StateWaiting} {
			out = append(out, graft.MetricSample{Name: "jobs_queue_depth", Help: "Jobs in the queue by state.", Kind: graft.Gauge,
				Labels: map[string]string{"state": st}, Value: float64(depth[st])})
		}
	}
	return out
}

// depth reads queue sizes, cached for 5s so scrapes stay cheap.
func (m *Metrics) depth() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.q == nil {
		return nil
	}
	if m.depthCache != nil && time.Since(m.depthAt) < 5*time.Second {
		return m.depthCache
	}
	ctx, cancel := context.WithTimeout(graft.Untraced(context.Background()), time.Second)
	defer cancel()
	if st, err := m.q.Stats(ctx); err == nil {
		m.depthCache, m.depthAt = st, time.Now()
	}
	return m.depthCache
}
