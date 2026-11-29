package bench

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestEndToEnd drives every framework over real loopback sockets with a
// closed-loop load generator. It is slow and noisy by nature, so it only runs
// when asked:
//
//	GRAFT_E2E=1 go test -run TestEndToEnd -v -timeout 30m .
//
// Knobs: E2E_CONNS (default 64), E2E_SECONDS per cell (default 3), E2E_ROUNDS
// (default 3; the median round is reported).
//
// Limits to keep in mind: the load generator runs on the same machine and the
// same cores as the server, so absolute numbers say little and the comparison
// between frameworks is what matters; every framework is hit by the same client.
func TestEndToEnd(t *testing.T) {
	if os.Getenv("GRAFT_E2E") == "" {
		t.Skip("set GRAFT_E2E=1 to run the end-to-end comparison")
	}
	conns := envInt("E2E_CONNS", 64)
	secs := envInt("E2E_SECONDS", 3)
	rounds := envInt("E2E_ROUNDS", 3)

	type fw struct {
		name  string
		start func(net.Listener) (stop func())
	}
	httpFW := func(name string, h http.Handler) fw {
		return fw{name, func(ln net.Listener) func() {
			srv := &http.Server{Handler: h}
			go srv.Serve(ln)
			return func() { srv.Close() }
		}}
	}
	fws := []fw{}
	for _, h := range Handlers() {
		fws = append(fws, httpFW(h.Name, h.H))
	}
	fws = append(fws, fw{"fiber", func(ln net.Listener) func() {
		app := Fiber()
		go app.Listener(ln)
		return func() { app.Shutdown() }
	}})

	fmt.Printf("\n%d connections, %ds per cell, median of %d rounds, GOMAXPROCS=%d\n", conns, secs, rounds, runtime.GOMAXPROCS(0))
	for _, sc := range []scenario{scenarioNamed("hello"), scenarioNamed("typed"), scenarioNamed("order")} {
		fmt.Printf("\nscenario %s\n%-16s %10s %9s %9s %9s %7s\n", sc.name, "framework", "req/s", "p50", "p99", "max", "errors")
		for _, f := range fws {
			var best []result
			for r := 0; r < rounds; r++ {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				stop := f.start(ln)
				best = append(best, load(t, "http://"+ln.Addr().String(), sc, conns, time.Duration(secs)*time.Second))
				stop()
			}
			sort.Slice(best, func(i, j int) bool { return best[i].rps < best[j].rps })
			m := best[len(best)/2]
			fmt.Printf("%-16s %10.0f %9s %9s %9s %7d\n", f.name, m.rps, m.p50, m.p99, m.max, m.errors)
			if m.errors > 0 {
				t.Errorf("%s/%s: %d failed requests", sc.name, f.name, m.errors)
			}
		}
	}
}

type result struct {
	rps           float64
	p50, p99, max time.Duration
	errors        int64
}

func load(t *testing.T, base string, sc scenario, conns int, d time.Duration) result {
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: conns, MaxConnsPerHost: conns}}
	defer client.CloseIdleConnections()
	do := func() error {
		var body io.Reader
		if sc.body != "" {
			body = bytes.NewReader([]byte(sc.body))
		}
		req, _ := http.NewRequest(sc.method, base+sc.target, body)
		for k, v := range sc.header {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("status %d", res.StatusCode)
		}
		return nil
	}
	run := func(d time.Duration, record bool) result {
		var (
			wg   sync.WaitGroup
			errs atomic.Int64
			mu   sync.Mutex
			all  []time.Duration
		)
		deadline := time.Now().Add(d)
		start := time.Now()
		for i := 0; i < conns; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var lat []time.Duration
				for time.Now().Before(deadline) {
					t0 := time.Now()
					if err := do(); err != nil {
						errs.Add(1)
						continue
					}
					if record {
						lat = append(lat, time.Since(t0))
					}
				}
				mu.Lock()
				all = append(all, lat...)
				mu.Unlock()
			}()
		}
		wg.Wait()
		el := time.Since(start)
		r := result{errors: errs.Load()}
		if len(all) > 0 {
			sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
			r.rps = float64(len(all)) / el.Seconds()
			r.p50, r.p99, r.max = all[len(all)/2].Round(time.Microsecond), all[len(all)*99/100].Round(time.Microsecond), all[len(all)-1].Round(time.Microsecond)
		}
		return r
	}
	run(time.Second, false) // warm-up: connections, pools, JIT-less but cache-warm
	return run(d, true)
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}
