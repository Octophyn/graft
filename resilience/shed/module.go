package shed

import (
	"log/slog"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/resilience"
	"github.com/Octophyn/graft/web"
)

// Module installs the load-shedding middleware on the router when
// resilience.shed.enabled is set. It needs web.Module() and resilience.Module().
//
//	graft.Run(web.Module(), resilience.Module(), shed.Module(), ...)
func Module() graft.Module {
	return graft.NewModule("resilience-shed",
		graft.ProvideConfig[Config]("resilience.shed"),
		graft.Invoke(func(cfg Config, reg *resilience.Registry, r *web.Router, log *slog.Logger) {
			if !cfg.Enabled {
				return
			}
			l := reg.Adaptive(resilience.AdaptiveConfig{Name: "http", Algorithm: resilience.Algorithm(cfg.Algorithm),
				Initial: cfg.InitialLimit, Min: cfg.MinLimit, Max: cfg.MaxLimit})
			r.Use(Middleware(l, Options{Status: cfg.Status, RetryAfter: cfg.RetryAfter}))
			log.Info("load shedding enabled", "algorithm", cfg.Algorithm, "initial_limit", cfg.InitialLimit, "max_limit", cfg.MaxLimit)
		}),
	)
}
