package httpclient

import (
	"github.com/Octophyn/graft/resilience"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

type reqKey struct{ method, host, status string }
type durKey struct{ method, host string }

// clientMetrics counts a client's calls. Labels are method, host and status:
// all bounded by what the application actually calls, never by URL paths.
type clientMetrics struct {
	mu                           sync.Mutex
	requests                     map[reqKey]uint64
	durSum                       map[durKey]float64
	durCount                     map[durKey]uint64
	nRetries, nDenied, nRejected uint64
}

func newClientMetrics() *clientMetrics {
	return &clientMetrics{requests: map[reqKey]uint64{}, durSum: map[durKey]float64{}, durCount: map[durKey]uint64{}}
}

func (m *clientMetrics) record(method, host string, status int, err error, d time.Duration) {
	st := strconv.Itoa(status)
	if err != nil {
		st = "error"
	}
	m.mu.Lock()
	m.requests[reqKey{method, host, st}]++
	k := durKey{method, host}
	m.durSum[k] += d.Seconds()
	m.durCount[k]++
	m.mu.Unlock()
}

func (m *clientMetrics) retried()         { m.mu.Lock(); m.nRetries++; m.mu.Unlock() }
func (m *clientMetrics) retryDenied()     { m.mu.Lock(); m.nDenied++; m.mu.Unlock() }
func (m *clientMetrics) circuitRejected() { m.mu.Lock(); m.nRejected++; m.mu.Unlock() }

// samples returns the client's metrics labelled with its name.
func (c *Client) samples() []graft.MetricSample {
	m := c.m
	m.mu.Lock()
	var out []graft.MetricSample
	rk := make([]reqKey, 0, len(m.requests))
	for k := range m.requests {
		rk = append(rk, k)
	}
	sort.Slice(rk, func(i, j int) bool {
		return rk[i].host+rk[i].method+rk[i].status < rk[j].host+rk[j].method+rk[j].status
	})
	for _, k := range rk {
		out = append(out, graft.MetricSample{Name: "http_client_requests_total", Help: "Outbound HTTP attempts by result (status \"error\" = no response).", Kind: graft.Counter,
			Labels: map[string]string{"client": c.name, "method": k.method, "host": k.host, "status": k.status}, Value: float64(m.requests[k])})
	}
	dk := make([]durKey, 0, len(m.durSum))
	for k := range m.durSum {
		dk = append(dk, k)
	}
	sort.Slice(dk, func(i, j int) bool { return dk[i].host+dk[i].method < dk[j].host+dk[j].method })
	for _, k := range dk {
		l := map[string]string{"client": c.name, "method": k.method, "host": k.host}
		out = append(out,
			graft.MetricSample{Name: "http_client_request_seconds_sum", Help: "Time spent in outbound HTTP attempts.", Kind: graft.Counter, Labels: l, Value: m.durSum[k]},
			graft.MetricSample{Name: "http_client_request_seconds_count", Help: "Outbound HTTP attempts.", Kind: graft.Counter, Labels: l, Value: float64(m.durCount[k])})
	}
	cl := map[string]string{"client": c.name}
	out = append(out,
		graft.MetricSample{Name: "http_client_retries_total", Help: "Retries performed.", Kind: graft.Counter, Labels: cl, Value: float64(m.nRetries)},
		graft.MetricSample{Name: "http_client_retries_denied_total", Help: "Retries skipped because the retry budget was spent.", Kind: graft.Counter, Labels: cl, Value: float64(m.nDenied)},
		graft.MetricSample{Name: "http_client_circuit_rejected_total", Help: "Calls rejected because every circuit was open.", Kind: graft.Counter, Labels: cl, Value: float64(m.nRejected)})
	m.mu.Unlock()

	for _, ep := range c.eps {
		open := 0.0
		if ep.br.State() != resilience.Closed {
			open = 1
		}
		out = append(out, graft.MetricSample{Name: "http_client_circuit_open", Help: "1 while an endpoint's circuit is open or half-open.", Kind: graft.Gauge,
			Labels: map[string]string{"client": c.name, "host": ep.base.Host}, Value: open})
	}
	return out
}
