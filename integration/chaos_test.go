package integration

// Chaos: faults that are worse than a service going away. Toxiproxy sits
// between the client and a real service and, while the client is in use,
// makes the connection stall (data stops, the connection stays open: what a
// dead peer behind a NAT or a hung server looks like), slow, reset or
// throttled. A stall is the hard case: nothing fails, so whatever waits without
// a deadline waits forever, and a reply lost in the stall never arrives even
// after the network heals. The application must bound every wait, report
// the fault, and recover by itself once the fault is removed.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// toxiproxy is a proxy in front of one upstream, created for one test.
type toxiproxy struct {
	t    *testing.T
	api  string
	name string
	Addr string // where clients connect: 127.0.0.1:port
}

var proxySeq atomic.Int64

// chaosProxy creates a Toxiproxy proxy to upstream ("host:port") and removes
// it when the test ends.
func chaosProxy(t *testing.T, upstream string) *toxiproxy {
	t.Helper()
	api := os.Getenv("GRAFT_IT_TOXIPROXY")
	if api == "" {
		if os.Getenv("GRAFT_IT_REQUIRED") == "1" {
			t.Fatal("GRAFT_IT_TOXIPROXY is needed: start the services with scripts/services.sh up")
		}
		t.Skip("GRAFT_IT_TOXIPROXY not set")
	}
	p := &toxiproxy{t: t, api: api, name: fmt.Sprintf("it-%d-%d", os.Getpid(), proxySeq.Add(1))}
	var created struct{ Listen string }
	p.call(http.MethodPost, "/proxies", map[string]any{"name": p.name, "listen": "127.0.0.1:0", "upstream": upstream, "enabled": true}, &created)
	p.Addr = created.Listen
	t.Cleanup(func() { p.call(http.MethodDelete, "/proxies/"+p.name, nil, nil) })
	return p
}

func (p *toxiproxy) call(method, path string, body, out any) {
	p.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, p.api+path, r)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatalf("toxiproxy %s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 && !(method == http.MethodDelete && res.StatusCode == http.StatusNotFound) {
		p.t.Fatalf("toxiproxy %s %s: %d %s", method, path, res.StatusCode, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			p.t.Fatalf("toxiproxy %s %s: %v", method, path, err)
		}
	}
}

// toxic adds a fault to both directions and returns a function that removes it.
func (p *toxiproxy) toxic(kind string, attrs map[string]any) (remove func()) {
	p.t.Helper()
	var names []string
	for _, stream := range []string{"downstream", "upstream"} {
		name := kind + "_" + stream
		p.call(http.MethodPost, "/proxies/"+p.name+"/toxics", map[string]any{"name": name, "type": kind, "stream": stream, "toxicity": 1.0, "attributes": attrs}, nil)
		names = append(names, name)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, n := range names {
				p.call(http.MethodDelete, "/proxies/"+p.name+"/toxics/"+n, nil, nil)
			}
		})
	}
}

// stall stops all data through existing and new connections, which stay open.
func (p *toxiproxy) stall() (heal func()) { return p.toxic("timeout", map[string]any{"timeout": 0}) }

// latency delays every chunk of data by d.
func (p *toxiproxy) latency(d time.Duration) (heal func()) {
	return p.toxic("latency", map[string]any{"latency": d.Milliseconds(), "jitter": 0})
}

// reset closes every connection with a TCP RST as soon as data passes.
func (p *toxiproxy) reset() (heal func()) { return p.toxic("reset_peer", map[string]any{"timeout": 0}) }

// via rewrites the first 127.0.0.1:port in a DSN or URL to the proxy's address.
var hostPort = regexp.MustCompile(`127\.0\.0\.1:\d+`)

func upstreamOf(t *testing.T, dsn string) string {
	t.Helper()
	m := hostPort.FindString(dsn)
	if m == "" {
		t.Fatalf("no 127.0.0.1:port in %q", dsn)
	}
	return m
}

func (p *toxiproxy) via(dsn string) string {
	return strings.Replace(dsn, hostPort.FindString(dsn), p.Addr, 1)
}

// within fails the test unless fn returns within limit, and reports how long it took.
func within(t *testing.T, what string, limit time.Duration, fn func()) time.Duration {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() { fn(); close(done) }()
	select {
	case <-done:
		return time.Since(start)
	case <-time.After(limit):
		t.Fatalf("%s did not return within %v (an unbounded wait on a stalled connection)", what, limit)
		return 0
	}
}

func ctxFor(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// logRecorder is a logger that keeps the messages of the records it gets, so a
// test can see what a background loop reported.
type logRecorder struct {
	mu   sync.Mutex
	msgs []string
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, rec.Level.String()+" "+rec.Message)
	return nil
}
func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *logRecorder) WithGroup(string) slog.Handler      { return r }

// logged reports whether a record containing s has been logged.
func (r *logRecorder) logged(s string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.msgs {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// count is how many records containing s have been logged.
func (r *logRecorder) count(s string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, m := range r.msgs {
		if strings.Contains(m, s) {
			n++
		}
	}
	return n
}
