// Package web is Graft's HTTP layer.
package web

import (
	"log/slog"

	"github.com/Octophyn/graft"
)

// Module provides Config (section "server"), *Router with production-default
// middleware, and the *Server component. Register routes from any module with
//
//	graft.Invoke(func(r *web.Router) {
//	    web.Get(r, "/ping", web.Endpoint[web.Empty, Pong]{Name: "ping", Run: ping})
//	})
//
// Routes are only ever registered as typed endpoints; there is no raw handler API.
func Module() graft.Module {
	return graft.NewModule("web",
		graft.ProvideConfig[Config]("server"),
		graft.Provide(
			func(cfg Config, log *slog.Logger) *Router { return defaultRouter(cfg, log) },
			NewServer,
			NewDocs,
		),
		graft.Invoke(mountDocsFor),
		graft.Invoke(func(d *Docs, a *graft.App) { d.surfaces = a.Surfaces }),
	)
}
