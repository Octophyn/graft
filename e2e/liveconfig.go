package e2e

// Configuration that changes while the application runs.
//
//   - graft.ProvideDynamicConfig[T](section) injects a *config.Dynamic[T];
//     Get() is a lock-free read of the current value, so read it on each use.
//   - Edit config/config.yaml and send SIGHUP (kill -HUP <pid>), or start with
//     graft.WatchConfig(interval): the files are re-read and every Dynamic is
//     rebound, all or nothing. An edit that fails validation (max_batch: 0)
//     changes nothing and is logged.
//   - Only Dynamic sections change; everything else (ports, pools, the modules)
//     keeps the value it started with.

import (
	"context"
	"sync/atomic"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

// SampleLimits is the samples.limits section.
type SampleLimits struct {
	MaxBatch int    `config:"max_batch" default:"50" validate:"min=1,max=1000"`
	Banner   string `default:"welcome" validate:"max=40"`
}

// LimitsRes is what the sample returns.
type LimitsRes struct {
	MaxBatch int    `json:"max_batch"`
	Banner   string `json:"banner"`
	Changes  int64  `json:"changes"` // how many reloads changed the section
}

// LimitsSampleModule registers the sample.
func LimitsSampleModule() graft.Module {
	return graft.NewModule("samples-limits",
		graft.ProvideDynamicConfig[SampleLimits]("samples.limits"),
		graft.Invoke(func(r *web.Router, limits *config.Dynamic[SampleLimits]) {
			var changes atomic.Int64
			limits.OnChange(func(_, _ SampleLimits) { changes.Add(1) }) // e.g. resize a pool
			web.Get(r.Group("/api/v1/samples"), "/limits", web.Endpoint[web.Empty, LimitsRes]{
				Name: "samples.limits", Summary: "config.Dynamic: values that change on reload", Tags: []string{"samples"},
				Run: func(context.Context, web.Empty) (LimitsRes, error) {
					l := limits.Get()
					return LimitsRes{MaxBatch: l.MaxBatch, Banner: l.Banner, Changes: changes.Load()}, nil
				},
			})
		}),
	)
}
