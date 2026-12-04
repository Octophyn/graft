package actuator

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"net/http/pprof"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Management endpoints are ordinary typed web endpoints, marked Hidden so they
// stay out of the application's API docs.
//
//	GET  /healthz /readyz /startupz     probes (open)
//	GET  /metrics                       Prometheus exposition (open)
//	GET  /_graft/info                   build, runtime and lifecycle info
//	GET  /_graft/beans                  DI graph, modules, startup order
//	GET  /_graft/config                 every config key, value (secrets masked) and source
//	GET  /_graft/routes                 registered routes
//	GET  /_graft/loggers                current log level
//	PUT  /_graft/loggers                change the log level at runtime
//	GET  /_graft/pprof[/{profile}]      Go profiling
//
// The /_graft endpoints need the bearer token when one is configured and are
// disabled outside dev unless a token is set (or sensitive: "on").

var errUnauthenticated = errs.Unauthorized("UNAUTHENTICATED", "a valid bearer token is required")

// tokenKeys is actuator.token. A rotation (a secret reference whose value
// changed) replaces it; the previous token is accepted until the rotation
// grace ends, so a scraper still using it is not cut off mid-rotation.
type tokenKeys struct {
	mu    sync.RWMutex
	cur   [32]byte
	prev  *[32]byte
	until time.Time
	now   func() time.Time
}

func newTokenKeys(token string) *tokenKeys {
	return &tokenKeys{cur: sha256.Sum256([]byte(token)), now: time.Now}
}

// valid compares digests: ConstantTimeCompare returns early for inputs of
// different lengths, which would tell a caller how long the token is. Both
// are always compared, so the timing does not tell which one matched.
func (k *tokenKeys) valid(got string) bool {
	sum := sha256.Sum256([]byte(got))
	k.mu.RLock()
	defer k.mu.RUnlock()
	ok := subtle.ConstantTimeCompare(sum[:], k.cur[:])
	if k.prev != nil {
		ok |= subtle.ConstantTimeCompare(sum[:], k.prev[:]) & boolInt(k.now().Before(k.until))
	}
	return ok == 1
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (k *tokenKeys) rotate(token string, grace time.Duration) bool {
	sum := sha256.Sum256([]byte(token))
	k.mu.Lock()
	defer k.mu.Unlock()
	if sum == k.cur {
		return false
	}
	prev := k.cur
	k.prev, k.cur, k.until = &prev, sum, k.now().Add(grace)
	return true
}

func tokenAuth(keys *tokenKeys) web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || !keys.valid(got) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="graft-management"`)
				web.WriteError(w, r, errUnauthenticated)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ---- responders

// healthStatus is a probe's answer: the health report as the envelope's data,
// a success envelope with 200 when UP, a failure envelope (HEALTH_DOWN) with
// 503 otherwise, so orchestrators can keep reading the status code alone.
type healthStatus struct{ res Result }

// errHealthDown is the failure of a probe whose report is not UP.
var errHealthDown = errs.Unavailable("HEALTH_DOWN", "one or more health checks are failing")

func (h healthStatus) Respond(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if h.res.Status == Up {
		web.WriteData(w, r, http.StatusOK, h.res)
		return nil
	}
	web.WriteEnvelope(w, r, http.StatusServiceUnavailable, web.Envelope[any]{
		Status: web.StatusFailure, Code: errHealthDown.Code, Msg: errHealthDown.Message, Data: h.res,
	})
	return nil
}

func healthResponse(r Result) healthStatus { return healthStatus{r} }

type metricsText struct{ m *Management }

func (t metricsText) Respond(w http.ResponseWriter, _ *http.Request) error {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	return t.m.metrics.WriteText(w, t.m.collectors()...)
}

type handlerResponse struct{ h http.Handler }

func (p handlerResponse) Respond(w http.ResponseWriter, r *http.Request) error {
	// net/http/pprof answers its errors as plain text: make them envelopes.
	web.EnvelopeErrors(p.h).ServeHTTP(w, r)
	return nil
}

// ---- payloads

// InfoResponse is returned by /_graft/info.
type InfoResponse struct {
	App           graft.Info `json:"app"`
	State         string     `json:"state"`
	UptimeSeconds float64    `json:"uptime_seconds"`
	Build         BuildInfo  `json:"build"`
}

// BuildInfo is taken from the Go toolchain's embedded build information.
type BuildInfo struct {
	GoVersion  string `json:"go_version"`
	Module     string `json:"module,omitempty"`
	Revision   string `json:"revision,omitempty"`
	RevisionAt string `json:"revision_time,omitempty"`
	Modified   bool   `json:"modified,omitempty"`
	Deps       int    `json:"dependencies"`
}

// BeansResponse is returned by /_graft/beans.
type BeansResponse struct {
	Modules []string `json:"modules"`
	Graph   []string `json:"graph"`
	Startup []string `json:"startup"`
}

// MigrationsResponse is returned by /_graft/migrations: the migration state of
// each database, as its module reports it (applied and pending migrations,
// edited, missing or dirty ones, schema drift).
type MigrationsResponse struct {
	Datasources []any `json:"datasources"`
}

// migrationReporter is implemented by components that manage migrations (the
// db module's *DB and *Datasources).
type migrationReporter interface {
	MigrationReports(ctx context.Context) []any
}

// ConfigResponse is returned by /_graft/config.
type ConfigResponse struct {
	Profile string         `json:"profile"`
	Entries []config.Entry `json:"entries"`
}

// RouteInfo is one entry of /_graft/routes.
type RouteInfo struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Name   string `json:"name,omitempty"`
	// Version is the API version of a route registered with web.Router.Version.
	Version string `json:"version,omitempty"`
	// Deprecated is set for a deprecated route; Sunset is its removal date, when it has one.
	Deprecated bool   `json:"deprecated,omitempty"`
	Sunset     string `json:"sunset,omitempty"`
}

// LoggersResponse describes the log level.
type LoggersResponse struct {
	Level   string `json:"level"`
	Managed bool   `json:"managed"` // false when a custom logger was supplied
}

// LevelBody is the body of PUT /_graft/loggers.
type LevelBody struct {
	Level string `json:"level"`
}

func (b *LevelBody) Fields() []web.Decl {
	return []web.Decl{web.Field(&b.Level).Required().OneOf("debug", "info", "warn", "error")}
}

// SetLevelReq is the request of PUT /_graft/loggers.
type SetLevelReq struct{ Body web.Body[LevelBody] }

type pprofReq struct{ Name web.Path[string] }

// ---- mounting

func (m *Management) mount(r *web.Router) {
	// The probes are open: a load balancer or Kubernetes calls them without
	// credentials, so they must answer even when security denies by default.
	hidden := func(name string) web.Endpoint[web.Empty, healthStatus] {
		return web.Endpoint[web.Empty, healthStatus]{Name: name, Hidden: true, Public: true}
	}

	live := hidden("actuator.liveness")
	live.Run = func(ctx context.Context, _ web.Empty) (healthStatus, error) {
		return healthResponse(m.health.Liveness(ctx)), nil
	}
	web.Get(r, "/healthz", live)

	ready := hidden("actuator.readiness")
	ready.Run = func(ctx context.Context, _ web.Empty) (healthStatus, error) {
		return healthResponse(m.health.Readiness(ctx)), nil
	}
	web.Get(r, "/readyz", ready)

	startup := hidden("actuator.startup")
	startup.Run = func(context.Context, web.Empty) (healthStatus, error) { return healthResponse(m.health.Startup()), nil }
	web.Get(r, "/startupz", startup)

	if m.cfg.Metrics {
		web.Get(r, "/metrics", web.Endpoint[web.Empty, metricsText]{
			Name: "actuator.metrics", Hidden: true, Public: true, // scraped without credentials; serve it on the management port to keep it private
			Run: func(context.Context, web.Empty) (metricsText, error) { return metricsText{m}, nil },
		})
	}

	if !m.sensitive {
		return
	}
	var mw []web.Middleware
	if m.tokens != nil {
		mw = append(mw, tokenAuth(m.tokens))
	}

	web.Get(r, "/_graft/info", web.Endpoint[web.Empty, InfoResponse]{
		Name: "actuator.info", Hidden: true, Middleware: mw,
		Run: func(context.Context, web.Empty) (InfoResponse, error) {
			return InfoResponse{App: m.info, State: m.app.State().String(), UptimeSeconds: time.Since(m.started).Seconds(), Build: buildInfo()}, nil
		},
	})
	web.Get(r, "/_graft/beans", web.Endpoint[web.Empty, BeansResponse]{
		Name: "actuator.beans", Hidden: true, Middleware: mw,
		Run: func(context.Context, web.Empty) (BeansResponse, error) {
			rep := m.app.Inspect()
			return BeansResponse{Modules: rep.Modules, Graph: rep.Graph, Startup: rep.Startup}, nil
		},
	})
	web.Get(r, "/_graft/migrations", web.Endpoint[web.Empty, MigrationsResponse]{
		Name: "actuator.migrations", Hidden: true, Middleware: mw,
		Run: func(ctx context.Context, _ web.Empty) (MigrationsResponse, error) {
			out := MigrationsResponse{Datasources: []any{}}
			for _, inst := range m.app.Container().Instances() {
				if rep, ok := inst.(migrationReporter); ok {
					out.Datasources = append(out.Datasources, rep.MigrationReports(ctx)...)
				}
			}
			return out, nil
		},
	})
	web.Get(r, "/_graft/config", web.Endpoint[web.Empty, ConfigResponse]{
		Name: "actuator.config", Hidden: true, Middleware: mw,
		Run: func(context.Context, web.Empty) (ConfigResponse, error) {
			return ConfigResponse{Profile: m.app.Config().Profile(), Entries: m.app.Config().Explain()}, nil
		},
	})
	web.Get(r, "/_graft/routes", web.Endpoint[web.Empty, []RouteInfo]{
		Name: "actuator.routes", Hidden: true, Middleware: mw,
		Run: func(context.Context, web.Empty) ([]RouteInfo, error) {
			out := []RouteInfo{}
			for _, rt := range m.router.Routes() {
				if !rt.Internal {
					ri := RouteInfo{Method: rt.Method, Path: rt.Pattern, Name: rt.Name, Version: rt.Version}
					if rt.Deprecated != nil {
						ri.Deprecated, ri.Sunset = true, rt.Deprecated.Sunset
					}
					out = append(out, ri)
				}
			}
			return out, nil
		},
	})
	if m.dev != nil {
		m.mountDevTools(r, mw)
	}
	web.Get(r, "/_graft/loggers", web.Endpoint[web.Empty, LoggersResponse]{
		Name: "actuator.loggers", Hidden: true, Middleware: mw,
		Run: func(context.Context, web.Empty) (LoggersResponse, error) { return m.loggers(), nil },
	})
	web.Put(r, "/_graft/loggers", web.Endpoint[SetLevelReq, LoggersResponse]{
		Name: "actuator.set_log_level", Hidden: true, Middleware: mw,
		Fails: []*errs.Error{errNotManaged},
		Run: func(_ context.Context, in SetLevelReq) (LoggersResponse, error) {
			lv := m.app.LogLevel()
			if lv == nil {
				return LoggersResponse{}, errNotManaged
			}
			if err := lv.UnmarshalText([]byte(in.Body.Value.Level)); err != nil {
				return LoggersResponse{}, errs.BadRequest("INVALID_LEVEL", err.Error())
			}
			m.log.Warn("log level changed at runtime", "level", lv.Level().String())
			return m.loggers(), nil
		},
	})

	pp := func(name string) handlerResponse { return handlerResponse{profile(name)} }
	web.Get(r, "/_graft/pprof", web.Endpoint[web.Empty, handlerResponse]{
		Name: "actuator.pprof_index", Hidden: true, Middleware: mw,
		Run: func(context.Context, web.Empty) (handlerResponse, error) {
			return handlerResponse{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("GET /_graft/pprof/{profile}: heap goroutine allocs block mutex threadcreate profile (CPU, ?seconds=N) trace cmdline symbol\n"))
			})}, nil
		},
	})
	web.Get(r, "/_graft/pprof/{name...}", web.Endpoint[pprofReq, handlerResponse]{
		Name: "actuator.pprof", Hidden: true, Middleware: mw,
		Run: func(_ context.Context, in pprofReq) (handlerResponse, error) { return pp(in.Name.Value), nil },
	})
}

var errNotManaged = errs.Conflict("LOGGER_NOT_MANAGED", "the application uses a custom logger, so its level cannot be changed here")

func (m *Management) loggers() LoggersResponse {
	lv := m.app.LogLevel()
	if lv == nil {
		return LoggersResponse{Level: "unknown"}
	}
	return LoggersResponse{Level: strings.ToLower(lv.Level().String()), Managed: true}
}

func profile(name string) http.Handler {
	switch name {
	case "cmdline":
		return http.HandlerFunc(pprof.Cmdline)
	case "profile":
		return http.HandlerFunc(pprof.Profile)
	case "symbol":
		return http.HandlerFunc(pprof.Symbol)
	case "trace":
		return http.HandlerFunc(pprof.Trace)
	}
	return pprof.Handler(name) // heap, goroutine, allocs, block, mutex, threadcreate; unknown names get a 404
}

func buildInfo() BuildInfo {
	out := BuildInfo{}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return out
	}
	out.GoVersion, out.Module, out.Deps = bi.GoVersion, bi.Main.Path, len(bi.Deps)
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			out.Revision = s.Value
		case "vcs.time":
			out.RevisionAt = s.Value
		case "vcs.modified":
			out.Modified = s.Value == "true"
		}
	}
	return out
}
