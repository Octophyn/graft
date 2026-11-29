// Command soak drives a running Graft application (the e2e test app) with a long,
// mixed, deliberately rude workload and records what the process holds on to:
// resident memory, Go heap, goroutines, file descriptors and threads. At the end
// it fits a line to the second part of each series and says whether anything is
// growing.
//
//	(cd e2e && go test -c -o /tmp/e2e.test .)
//	GRAFT_E2E_SERVE=1 GRAFT_PROFILE=dev E2E_DATABASE_DSN='file:/tmp/soak.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)' \
//	  /tmp/e2e.test -test.run TestServe -test.timeout 0 &
//	go run ./bench/soak -url http://127.0.0.1:8099 -pid $! -duration 30m -out soak.csv
//
// The workload: CRUD on notes (with failing, retrying and poisoned titles so the
// jobs, outbox and dead-letter paths run), parameter binding, invalid and
// unknown requests, a fresh TCP connection for one request in five, SSE streams
// and WebSocket sessions that are sometimes closed politely and sometimes cut
// off, and a metrics scrape. The process is sampled every -every.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft/web/ws"
)

func main() {
	base := flag.String("url", "http://127.0.0.1:8099", "base URL of the application")
	pid := flag.Int("pid", 0, "process id to sample (/proc)")
	dur := flag.Duration("duration", 30*time.Minute, "how long to run")
	every := flag.Duration("every", 10*time.Second, "sampling interval")
	workers := flag.Int("workers", 16, "concurrent workers")
	rate := flag.Int("rate", 400, "target requests per second overall (0: unthrottled)")
	out := flag.String("out", "soak.csv", "CSV of the samples")
	flag.Parse()
	if *pid == 0 {
		fmt.Fprintln(os.Stderr, "soak: -pid is required")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *dur)
	defer cancel()

	st := &stats{}
	var tick <-chan time.Time
	if *rate > 0 {
		t := time.NewTicker(time.Second / time.Duration(*rate))
		defer t.Stop()
		tick = t.C
	}
	var wg sync.WaitGroup
	for i := 0; i < *workers; i++ {
		wg.Add(1)
		go func(seed uint64) {
			defer wg.Done()
			w := newWorker(*base, st, rand.New(rand.NewPCG(seed, 7)))
			for ctx.Err() == nil {
				if tick != nil {
					select {
					case <-tick:
					case <-ctx.Done():
						return
					}
				}
				w.step(ctx)
			}
		}(uint64(i + 1))
	}

	f, err := os.Create(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	fmt.Fprintln(f, "t_seconds,rss_kb,heap_live_bytes,go_memory_total_bytes,goroutines,fds,threads,requests,errors,streams,sockets")
	sampler := &http.Client{Timeout: 5 * time.Second}
	start := time.Now()
	var rows []sample
	tk := time.NewTicker(*every)
	defer tk.Stop()
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-tk.C:
			s, err := take(sampler, *base, *pid)
			if err != nil {
				fmt.Fprintln(os.Stderr, "sample:", err)
				continue
			}
			s.t = time.Since(start).Seconds()
			s.requests, s.errors, s.streams, s.sockets = st.requests.Load(), st.errors.Load(), st.streams.Load(), st.sockets.Load()
			rows = append(rows, s)
			fmt.Fprintf(f, "%.0f,%d,%.0f,%.0f,%.0f,%d,%d,%d,%d,%d,%d\n", s.t, s.rss, s.heap, s.total, s.goroutines, s.fds, s.threads, s.requests, s.errors, s.streams, s.sockets)
			f.Sync()
		}
	}
	wg.Wait()
	st.mu.Lock()
	for k, n := range st.byKind {
		fmt.Printf("error x%d: %s\n", n, k)
	}
	st.mu.Unlock()
	report(rows, st)
}

type stats struct {
	requests, errors, streams, sockets atomic.Int64
	mu                                 sync.Mutex
	byKind                             map[string]int
}

// fail counts an error under a short kind ("DELETE status 401"), so the report
// says what went wrong instead of only how often.
func (s *stats) fail(what string, err error) {
	s.errors.Add(1)
	kind := what + ": " + err.Error()
	if len(kind) > 90 {
		kind = kind[:90]
	}
	s.mu.Lock()
	if s.byKind == nil {
		s.byKind = map[string]int{}
	}
	s.byKind[kind]++
	s.mu.Unlock()
}

// ---- workload

type worker struct {
	base   string
	st     *stats
	r      *rand.Rand
	keep   *http.Client
	fresh  *http.Client
	notes  []int64
	wsBase string
	token  string
	tokenT time.Time
}

func newWorker(base string, st *stats, r *rand.Rand) *worker {
	return &worker{base: base, st: st, r: r,
		keep:   &http.Client{Timeout: 10 * time.Second},
		fresh:  &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}},
		wsBase: strings.Replace(base, "http", "ws", 1)}
}

const api = "/api/v1/samples"

func (w *worker) step(ctx context.Context) {
	n := w.r.IntN(100)
	switch {
	case n < 22:
		w.createNote(ctx)
	case n < 40:
		w.getNote(ctx)
	case n < 48:
		w.call(ctx, "GET", api+"/notes?limit=20", "", nil, 200)
	case n < 52:
		w.deleteNote(ctx)
	case n < 62:
		w.call(ctx, "GET", fmt.Sprintf("%s/params/%d?tags=a,b&timeout=1500ms", api, 1+w.r.IntN(1000)), "", map[string]string{"X-Trace-Id": "soak"}, 200)
	case n < 68:
		w.call(ctx, "GET", "/hello/soak", "", nil, 200)
	case n < 76: // invalid requests are part of life
		bad := []struct {
			path   string
			status int
		}{{api + "/params/0", 422}, {api + "/notes/abc", 400}, {api + "/notes?limit=9999", 422}, {"/no/such/route", 404}, {api + "/notes/999999999", 404}}
		b := bad[w.r.IntN(len(bad))]
		w.call(ctx, "GET", b.path, "", nil, b.status)
	case n < 80:
		w.call(ctx, "POST", api+"/notes", `{"title":`, map[string]string{"Content-Type": "application/json"}, 400)
	case n < 84:
		w.call(ctx, "GET", "/metrics", "", nil, 200)
	case n < 86:
		w.call(ctx, "GET", "/readyz", "", nil, 200)
	case n < 92:
		w.sse(ctx)
	default:
		w.websocket(ctx)
	}
}

func (w *worker) client() *http.Client {
	if w.r.IntN(5) == 0 {
		w.st.sockets.Add(1)
		return w.fresh
	}
	return w.keep
}

func (w *worker) do(ctx context.Context, method, path, body string, hdr map[string]string) (int, []byte, error) {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, w.base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if method == "DELETE" { // the only authenticated call in the mix
		if tok := w.login(ctx); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	res, err := w.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, b, nil
}

// login returns a bearer token, renewed every few minutes (tokens expire).
func (w *worker) login(ctx context.Context) string {
	if w.token != "" && time.Since(w.tokenT) < 5*time.Minute {
		return w.token
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", w.base+"/api/v1/auth/token", strings.NewReader(`{"username":"ada","password":"lovelace"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := w.keep.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	var t struct {
		Access string `json:"access_token"`
	}
	if res.StatusCode == 200 && json.NewDecoder(res.Body).Decode(&t) == nil {
		w.token, w.tokenT = t.Access, time.Now()
	}
	return w.token
}

func (w *worker) call(ctx context.Context, method, path, body string, hdr map[string]string, want int) {
	if ctx.Err() != nil {
		return
	}
	w.st.requests.Add(1)
	code, _, err := w.do(ctx, method, path, body, hdr)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		w.st.fail(method+" "+path, err)
	} else if code != want {
		w.st.fail(method+" "+path, fmt.Errorf("status %d, want %d", code, want))
	}
}

var jsonHdr = map[string]string{"Content-Type": "application/json"}

func (w *worker) createNote(ctx context.Context) {
	title := "soak note " + strconv.Itoa(w.r.IntN(1e6))
	switch w.r.IntN(20) {
	case 0:
		title = "flaky: " + title // fails once, then the retry succeeds
	case 1:
		title = "poison: " + title // ends in the dead-letter topic
	}
	b, _ := json.Marshal(map[string]string{"title": title})
	w.st.requests.Add(1)
	code, body, err := w.do(ctx, "POST", api+"/notes", string(b), jsonHdr)
	if ctx.Err() != nil {
		return
	}
	if err != nil || code != 201 {
		w.st.fail("create note", fmt.Errorf("%v status %d", err, code))
		return
	}
	var n struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(body, &n) == nil && n.ID > 0 {
		w.notes = append(w.notes, n.ID)
	}
}

func (w *worker) getNote(ctx context.Context) {
	if len(w.notes) == 0 {
		return
	}
	w.call(ctx, "GET", fmt.Sprintf("%s/notes/%d", api, w.notes[w.r.IntN(len(w.notes))]), "", nil, 200)
}

// deleteNote keeps the table (and so the database) from growing without bound.
func (w *worker) deleteNote(ctx context.Context) {
	if len(w.notes) == 0 {
		return
	}
	i := w.r.IntN(len(w.notes))
	id := w.notes[i]
	w.notes = append(w.notes[:i], w.notes[i+1:]...)
	w.call(ctx, "DELETE", fmt.Sprintf("%s/notes/%d", api, id), "", nil, 204)
}

// sse opens a finite ticker stream and reads a couple of events; half the time
// it then hangs up without reading the rest.
func (w *worker) sse(ctx context.Context) {
	w.st.streams.Add(1)
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, "GET", w.base+api+"/events/ticker?count=20&interval_ms=50", nil)
	res, err := (&http.Client{}).Do(req)
	if err != nil {
		if ctx.Err() == nil {
			w.st.fail("sse", err)
		}
		return
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	want := 2 + w.r.IntN(3)
	if w.r.IntN(2) == 0 {
		want = 1 << 30 // read it all
	}
	events := 0
	for sc.Scan() && events < want {
		if strings.HasPrefix(sc.Text(), "event:") {
			events++
		}
	}
}

func (w *worker) websocket(ctx context.Context) {
	w.st.streams.Add(1)
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	room := fmt.Sprintf("room%d", w.r.IntN(5))
	c, _, err := ws.Dial(cctx, w.wsBase+api+"/ws/rooms/"+room+"?name=soak", ws.DialOptions{})
	if err != nil {
		if ctx.Err() == nil {
			w.st.fail("ws dial", err)
		}
		return
	}
	for i := 0; i < 1+w.r.IntN(3); i++ {
		if err := c.WriteMessage(cctx, ws.Text, []byte(`{"text":"hello from the soak"}`)); err != nil {
			break
		}
		if _, _, err := c.ReadMessage(cctx); err != nil {
			break
		}
	}
	if w.r.IntN(2) == 0 {
		_ = c.Close(ws.CloseNormal, "bye")
		_, _, _ = c.ReadMessage(cctx) // let the handshake finish
	}
	c.CloseNow() // otherwise: cut off without a goodbye
}

// ---- sampling

type sample struct {
	t                float64
	rss              int64
	heap, total      float64
	goroutines       float64
	fds, threads     int
	requests, errors int64
	streams, sockets int64
}

func take(c *http.Client, base string, pid int) (sample, error) {
	var s sample
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return s, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(l, "VmRSS:"):
			s.rss, _ = strconv.ParseInt(strings.Fields(l)[1], 10, 64)
		case strings.HasPrefix(l, "Threads:"):
			s.threads, _ = strconv.Atoi(strings.Fields(l)[1])
		}
	}
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return s, err
	}
	s.fds = len(fds)
	res, err := c.Get(base + "/metrics")
	if err != nil {
		return s, err
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		v, _ := strconv.ParseFloat(f[1], 64)
		switch f[0] {
		case "go_heap_live_bytes":
			s.heap = v
		case "go_memory_total_bytes":
			s.total = v
		case "go_goroutines":
			s.goroutines = v
		}
	}
	return s, nil
}

// ---- analysis

type series struct {
	name string
	unit string
	get  func(sample) float64
	// tolerance: growth per hour, as a fraction of the series' level, below
	// which the series counts as flat. Goroutines and descriptors have none: they
	// must come back down to where they were.
	tolerance float64
	// minSlope is an absolute slope per hour below which the series is flat
	// whatever the percentage says: one thread more on a base of fourteen is not
	// a leak.
	minSlope float64
	// footprint series are reported but do not fail the run: resident and mapped
	// memory wander with the runtime's own reuse and fragmentation (the OS may take
	// pages back, or the heap may keep free spans) even when nothing is retained.
	// What a leak does is raise the live heap, which is gated.
	footprint bool
}

func report(rows []sample, st *stats) {
	fmt.Printf("\nsoak finished: %d samples over %.0f s, %d requests, %d errors, %d streams, %d fresh connections\n",
		len(rows), last(rows).t, st.requests.Load(), st.errors.Load(), st.streams.Load(), st.sockets.Load())
	if len(rows) < 12 {
		fmt.Println("too few samples to judge a trend (need at least 12)")
		return
	}
	// Ignore the first 40%: caches fill, retention windows fill, pools grow and
	// the runtime settles. Against the e2e app at 400 requests/s the slowest of
	// those takes about 25 minutes, so a shorter run reads warm-up as growth.
	tail := rows[len(rows)*2/5:]
	fmt.Printf("trend over the last %.0f s (the first 40%% is warm-up and ignored)\n", last(rows).t-tail[0].t)
	if last(rows).t < 40*60 {
		fmt.Println("warning: runs shorter than 40 minutes cannot tell warm-up from growth; treat a GROWING verdict as unproven and run longer")
	}
	fmt.Println()
	fmt.Printf("%-22s %12s %12s %14s %10s  %s\n", "series", "start", "end", "slope/hour", "growth", "verdict")
	problems := 0
	for _, s := range []series{
		{"rss (footprint)", "KiB", func(x sample) float64 { return float64(x.rss) }, 0.10, 0, true},
		{"live heap (after GC)", "B", func(x sample) float64 { return x.heap }, 0.10, 0, false},
		{"runtime total (footprint)", "B", func(x sample) float64 { return x.total }, 0.10, 0, true},
		{"goroutines", "", func(x sample) float64 { return x.goroutines }, 0.02, 20, false},
		{"open fds", "", func(x sample) float64 { return float64(x.fds) }, 0.02, 20, false},
		{"threads", "", func(x sample) float64 { return float64(x.threads) }, 0.05, 10, false},
	} {
		slope := fit(tail, s.get) * 3600 // per hour
		mean := 0.0
		for _, r := range tail {
			mean += s.get(r)
		}
		mean /= float64(len(tail))
		growth := 0.0
		if mean > 0 {
			growth = slope / mean
		}
		verdict := "flat"
		if growth > s.tolerance && slope > s.minSlope {
			if s.footprint {
				verdict = "rising (footprint, not gated)"
			} else {
				verdict = "GROWING"
				problems++
			}
		}
		fmt.Printf("%-22s %12.0f %12.0f %14.1f %9.1f%%  %s\n", s.name+" "+s.unit, s.get(tail[0]), s.get(last(rows)), slope, growth*100, verdict)
	}
	if problems == 0 {
		fmt.Println("\nnothing is growing beyond its tolerance")
	} else {
		fmt.Printf("\n%d series are growing: look at them before calling this clean\n", problems)
		os.Exit(1)
	}
}

func last(rows []sample) sample {
	if len(rows) == 0 {
		return sample{}
	}
	return rows[len(rows)-1]
}

// fit returns the least-squares slope of get(sample) against time, per second.
func fit(rows []sample, get func(sample) float64) float64 {
	var n, sx, sy, sxx, sxy float64
	for _, r := range rows {
		x, y := r.t, get(r)
		n++
		sx += x
		sy += y
		sxx += x * x
		sxy += x * y
	}
	d := n*sxx - sx*sx
	if d == 0 || math.IsNaN(d) {
		return 0
	}
	return (n*sxy - sx*sy) / d
}
