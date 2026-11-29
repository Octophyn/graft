package actuator

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// Health runs health checks. Components that implement graft.HealthChecker
// (the database, for example) are discovered automatically; add your own with
// Add and AddLiveness.
//
// Readiness answers "may traffic be sent here?": the app must be fully started
// (and not shutting down) and every readiness check must pass. Liveness
// answers "is the process wedged?" and by default has no checks, so it only
// fails if the process cannot answer at all: do not put dependencies in it, or
// a database outage will restart healthy pods.
type Health struct {
	cfg     Config
	details bool
	app     *graft.App

	checksMu sync.Mutex // guards checks
	checks   []check
	evalMu   sync.Mutex // serialises evaluation and guards cache, so concurrent probes share one run
	cache    map[string]cached
}

type check struct {
	name     string
	fn       func(context.Context) error
	liveness bool
}

type cached struct {
	at  time.Time
	res Result
}

// Status values.
const (
	Up   = "UP"
	Down = "DOWN"
)

// Result is a health report.
type Result struct {
	Status     string               `json:"status"`
	Components map[string]Component `json:"components,omitempty"`
}

// Component is one check's outcome. Error is present only when details are enabled.
type Component struct {
	Status     string  `json:"status"`
	Error      string  `json:"error,omitempty"`
	DurationMs float64 `json:"duration_ms"`
}

// newHealth builds the health service.
func newHealth(cfg Config, info graft.Info, app *graft.App) *Health {
	return &Health{cfg: cfg, app: app, details: modeOn(cfg.Details, info.Profile), cache: map[string]cached{}}
}

// modeOn resolves an on/off/auto setting: auto is on except in prod profiles.
func modeOn(mode, profile string) bool {
	switch mode {
	case "on":
		return true
	case "off":
		return false
	}
	return profile != "prod" && profile != "production"
}

// Add registers a readiness check.
func (h *Health) Add(name string, fn func(context.Context) error) {
	h.checksMu.Lock()
	defer h.checksMu.Unlock()
	h.checks = append(h.checks, check{name: name, fn: fn})
}

// AddLiveness registers a liveness check. Use sparingly (see Health).
func (h *Health) AddLiveness(name string, fn func(context.Context) error) {
	h.checksMu.Lock()
	defer h.checksMu.Unlock()
	h.checks = append(h.checks, check{name: name, fn: fn, liveness: true})
}

// Readiness reports whether the application can take traffic.
func (h *Health) Readiness(ctx context.Context) Result {
	if !h.app.Ready() {
		// Never cached: the flip to "not ready" at shutdown must be immediate so
		// load balancers stop sending traffic.
		return Result{Status: Down, Components: map[string]Component{"lifecycle": h.component(Down, fmt.Errorf("application is %s", h.app.State()), 0)}}
	}
	res := h.run(ctx, "readiness", false)
	// Report the lifecycle state alongside the checks; copy, since res is cached.
	comps := make(map[string]Component, len(res.Components)+1)
	for k, v := range res.Components {
		comps[k] = v
	}
	comps["lifecycle"] = Component{Status: Up}
	res.Components = comps
	return res
}

// Liveness reports whether the process is healthy.
func (h *Health) Liveness(ctx context.Context) Result { return h.run(ctx, "liveness", true) }

// Startup reports whether startup has completed.
func (h *Health) Startup() Result {
	if s := h.app.State(); s == graft.StateNew || s == graft.StateStarting {
		return Result{Status: Down, Components: map[string]Component{"lifecycle": h.component(Down, fmt.Errorf("application is %s", s), 0)}}
	}
	return Result{Status: Up}
}

func (h *Health) component(status string, err error, d time.Duration) Component {
	c := Component{Status: status, DurationMs: float64(d.Microseconds()) / 1000}
	if err != nil && h.details {
		c.Error = err.Error()
	}
	return c
}

func (h *Health) gather(liveness bool) []check {
	h.checksMu.Lock()
	out := make([]check, 0, len(h.checks)+4)
	for _, c := range h.checks {
		if c.liveness == liveness {
			out = append(out, c)
		}
	}
	h.checksMu.Unlock()
	if !liveness {
		for _, inst := range h.app.Container().Instances() {
			if hc, ok := inst.(graft.HealthChecker); ok {
				out = append(out, check{name: hc.HealthName(), fn: hc.HealthCheck})
			}
		}
	}
	return out
}

func (h *Health) run(ctx context.Context, kind string, liveness bool) Result {
	h.evalMu.Lock()
	defer h.evalMu.Unlock()
	if c, ok := h.cache[kind]; ok && h.cfg.CacheTTL > 0 && time.Since(c.at) < h.cfg.CacheTTL {
		return c.res
	}
	checks := h.gather(liveness)
	res := Result{Status: Up}
	if len(checks) > 0 {
		res.Components = make(map[string]Component, len(checks))
		type outcome struct {
			name string
			c    Component
		}
		ch := make(chan outcome, len(checks))
		for _, c := range checks {
			go func() {
				start := time.Now()
				cctx, cancel := context.WithTimeout(ctx, h.cfg.CheckTimeout)
				defer cancel()
				done := make(chan error, 1)
				go func() {
					defer func() {
						if p := recover(); p != nil {
							done <- fmt.Errorf("check panicked: %v", p)
						}
					}()
					done <- c.fn(cctx)
				}()
				var err error
				select {
				case err = <-done:
				case <-cctx.Done():
					err = fmt.Errorf("timed out after %s", h.cfg.CheckTimeout)
				}
				st := Up
				if err != nil {
					st = Down
				}
				ch <- outcome{c.name, h.component(st, err, time.Since(start))}
			}()
		}
		for range checks {
			o := <-ch
			name := o.name
			for i := 2; ; i++ { // keep duplicate names distinct
				if _, dup := res.Components[name]; !dup {
					break
				}
				name = fmt.Sprintf("%s-%d", o.name, i)
			}
			res.Components[name] = o.c
			if o.c.Status == Down {
				res.Status = Down
			}
		}
	}
	h.cache[kind] = cached{time.Now(), res}
	return res
}

// names returns sorted component names (stable test output).
func (r Result) names() []string {
	out := make([]string, 0, len(r.Components))
	for n := range r.Components {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
