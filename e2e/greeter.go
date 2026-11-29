package e2e

// Dependency injection + lifecycle.
//
//   - Clock is an interface; ProvideAs binds the concrete type to it.
//   - Greeter and Heartbeat are plain structs built by constructors; their
//     dependencies are resolved by type, in any registration order.
//   - Heartbeat implements Start/Stop/Run: the app detects them by interface
//     and calls Start in dependency order, Stop in reverse, and runs Run in
//     a goroutine that ends when the app shuts down.
//   - HeartbeatConfig is bound from the "heartbeat" config section.
//   - OnStart/OnStop are module-level hooks.

import (
	"context"
	"log/slog"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// Clock is an interface dependency, bound to a concrete type by the module.
type Clock interface{ Now() time.Time }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// Greeter is a plain service: constructor injection, no framework types.
type Greeter struct {
	clock Clock
	log   *slog.Logger
}

func NewGreeter(c Clock, log *slog.Logger) *Greeter { return &Greeter{c, log} }

func (g *Greeter) Greet(name string) string {
	return "hello " + name + " at " + g.clock.Now().Format(time.RFC3339)
}

type HeartbeatConfig struct {
	Interval time.Duration `default:"5s" validate:"min=100ms"`
	Greeting string        `default:"world"`
}

// Heartbeat is a background worker.
type Heartbeat struct {
	g   *Greeter
	log *slog.Logger
	cfg HeartbeatConfig
}

func NewHeartbeat(g *Greeter, log *slog.Logger, cfg HeartbeatConfig) *Heartbeat {
	return &Heartbeat{g, log, cfg}
}

func (h *Heartbeat) Start(context.Context) error { h.log.Info("heartbeat starting"); return nil }
func (h *Heartbeat) Stop(context.Context) error  { h.log.Info("heartbeat stopped"); return nil }
func (h *Heartbeat) Run(ctx context.Context) error {
	t := time.NewTicker(h.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			h.log.Info(h.g.Greet(h.cfg.Greeting))
		}
	}
}

type HelloReq struct{ Name web.Path[string] }

func (r *HelloReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.Name).Doc("Who to greet").Example("ada").MinLen(1)}
}

func GreeterModule() graft.Module {
	return graft.NewModule("greeter",
		graft.ProvideAs[Clock](func() systemClock { return systemClock{} }),
		graft.ProvideConfig[HeartbeatConfig]("heartbeat"),
		graft.Provide(NewGreeter, NewHeartbeat),
		graft.Invoke(func(g *Greeter, log *slog.Logger) { log.Info(g.Greet("startup")) }),
		graft.OnStart(func(context.Context) error { slog.Info("greeter module: OnStart hook"); return nil }),
		graft.OnStop(func(context.Context) error { slog.Info("greeter module: OnStop hook"); return nil }),
		graft.Invoke(func(r *web.Router, g *Greeter) {
			web.Get(r, "/hello/{name}", web.Endpoint[HelloReq, Text]{
				Name: "hello", Summary: "Greeting from the injected Greeter service", Tags: []string{"samples"},
				Run: func(_ context.Context, in HelloReq) (Text, error) { return Text(g.Greet(in.Name.Value) + "\n"), nil },
			})
		}),
	)
}
