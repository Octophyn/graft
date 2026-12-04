// Package actuator adds production operations endpoints and metrics to a
// Graft application: health and readiness probes, Prometheus metrics, runtime
// log-level control and inspection endpoints.
package actuator

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

// Module provides Config (section "actuator"), *Metrics, *Health and the
// *Management component.
//
// Install web.Module() as well. Anything in the container that implements
// graft.HealthChecker or graft.MetricsSource (for example *db.DB) is picked up
// automatically.
func Module() graft.Module {
	return graft.NewModule("actuator",
		graft.ProvideConfig[Config]("actuator"),
		graft.Provide(NewMetrics, newRuntimeMetrics, newHealth, newManagement),
	)
}

// Management mounts the endpoints and, when actuator.port is set, runs the
// separate management server.
type Management struct {
	cfg       Config
	info      graft.Info
	app       *graft.App
	log       *slog.Logger
	router    *web.Router // the application's router
	metrics   *Metrics
	health    *Health
	sensitive bool
	started   time.Time
	server    *web.Server // nil when served on the main server
	dev       *devTools   // nil unless the dev tools are on
	tokens    *tokenKeys  // actuator.token, nil when none is set
}

// newManagement wires the endpoints onto the main router, or onto a private
// router served on its own port.
func newManagement(cfg Config, raw *config.Config, info graft.Info, app *graft.App, log *slog.Logger, router *web.Router, m *Metrics, h *Health) (*Management, error) {
	mg := &Management{cfg: cfg, info: info, app: app, log: log, router: router, metrics: m, health: h,
		started: time.Now()}
	if cfg.Token != "" {
		mg.tokens = newTokenKeys(cfg.Token)
		raw.OnSecretRotation(func(r config.SecretRotation) {
			c, err := config.Bind[Config](raw, "actuator")
			if err != nil || c.Token == "" {
				log.Error("actuator: rotated settings rejected; keeping the current token", "error", err)
				return
			}
			if mg.tokens.rotate(c.Token, r.Grace) {
				log.Info("actuator: token rotated; the previous one is accepted until the grace ends", "grace", r.Grace)
			}
		})
	}
	switch cfg.Sensitive {
	case "on":
		mg.sensitive = true
	case "off":
	default:
		mg.sensitive = cfg.Token != "" || modeOn("auto", info.Profile)
	}
	if mg.sensitive && cfg.Token == "" && !loopback(cfg.Host, cfg.Port) {
		log.Warn("the management endpoints (/_graft/*: config, beans, pprof, log level) are open without a token"+
			" on a network-reachable address: set actuator.token, serve them on a loopback or private actuator.port, or run with GRAFT_PROFILE=prod",
			"profile", info.Profile)
	}
	if cfg.Metrics {
		router.Use(m.HTTP()) // request metrics for the application's routes
	}
	switch cfg.DevTools {
	case "on":
		if info.Profile == "prod" || info.Profile == "production" {
			return nil, errors.New("actuator.devtools is \"on\" in the prod profile: the dev tools keep request details in memory and expose internals; remove it")
		}
		mg.dev = newDevTools()
	case "auto":
		if graft.DevMode() && info.Profile != "prod" && info.Profile != "production" {
			mg.dev = newDevTools()
		}
	}
	if mg.dev != nil {
		router.Use(mg.dev.middleware())
	}
	target := router
	if cfg.Port > 0 {
		target = web.NewRouter()
		target.Use(web.RequestID(), web.Recover(log), web.SecureHeaders())
		wc := web.DefaultConfig()
		wc.Host, wc.Port, wc.AccessLog = cfg.Host, cfg.Port, false // docs stay off: DefaultConfig leaves them disabled
		mg.server = web.NewServer(wc, target, log.With("server", "management"))
	}
	mg.mount(target)
	return mg, nil
}

// Start runs the management server when one is configured.
func (m *Management) Start(ctx context.Context) error {
	if m.server == nil {
		return nil
	}
	return m.server.Start(ctx)
}

// Stop stops the management server.
func (m *Management) Stop(ctx context.Context) error {
	if m.dev != nil {
		m.dev.stop()
	}
	if m.server == nil {
		return nil
	}
	return m.server.Stop(ctx)
}

// Addr returns the management listener address, or "" when served on the main server.
func (m *Management) Addr() string {
	if m.server == nil {
		return ""
	}
	return m.server.Addr()
}

// collectors returns everything components report (runtime, database pool,
// caches, jobs, ...). The registry itself is rendered directly, so it is skipped
// here to avoid reporting it twice.
func (m *Management) collectors() []Collector { return []Collector{m.fromComponents} }

func (m *Management) fromComponents() []graft.MetricSample {
	var out []graft.MetricSample
	for _, inst := range m.app.Container().Instances() {
		if inst == any(m.metrics) {
			continue
		}
		if src, ok := inst.(graft.MetricsSource); ok {
			out = append(out, src.Metrics()...)
		}
	}
	return out
}

// loopback reports whether the management endpoints are served only on this
// machine: a separate actuator.port bound to a loopback address.
func loopback(host string, port int) bool {
	if port == 0 {
		return false // they share the application's listener
	}
	switch host {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}
