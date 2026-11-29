package e2e

// Configuration provenance, the DI graph and application state.
//
// FeatureConfig is bound from the "features" section (config.yaml), with
// defaults, validation and a secret that is masked everywhere it is shown.

import (
	"context"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

type FeatureConfig struct {
	GreetingStyle string `default:"plain" validate:"oneof=plain shout"`
	MaxItems      int    `default:"10" validate:"min=1,max=1000"`
	APIKey        string `secret:"true" default:"not-a-real-key"`
}

type ConfigView struct {
	Profile string         `json:"profile"`
	Entries []config.Entry `json:"entries"`
}

type DIView struct {
	App   graft.Info `json:"app"`
	State string     `json:"state"`
	Graph []string   `json:"graph"`
}

func IntrospectionModule() graft.Module {
	return graft.NewModule("samples-introspection",
		graft.ProvideConfig[FeatureConfig]("features"),
		graft.Invoke(func(r *web.Router, cfg *config.Config, app *graft.App, _ FeatureConfig) {
			api := r.Group("/api/v1/samples")

			web.Get(api, "/config", web.Endpoint[web.Empty, ConfigView]{
				Name: "samples.config", Summary: "Every bound config key, its value and which source won", Tags: []string{"samples"},
				Run: func(context.Context, web.Empty) (ConfigView, error) {
					return ConfigView{Profile: cfg.Profile(), Entries: cfg.Explain()}, nil
				},
			})

			web.Get(api, "/di", web.Endpoint[web.Empty, DIView]{
				Name: "samples.di", Summary: "DI graph and lifecycle state", Tags: []string{"samples"},
				Run: func(context.Context, web.Empty) (DIView, error) {
					return DIView{App: app.Info(), State: app.State().String(), Graph: app.Container().Graph()}, nil
				},
			})
		}),
	)
}
