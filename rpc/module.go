// Package rpc is Graft's gRPC module: a server component and client helpers
// that behave like the rest of the framework. Methods are declared as typed Go
// values (no .proto-generated gRPC stubs needed, only protoc-gen-go messages),
// run behind the same cross-cutting concerns as HTTP endpoints (request id,
// tracing, metrics, access log, panic recovery, error mapping, authentication
// by the security module, timeouts), and are visible to grpcurl in dev through
// reflection.
package rpc

import (
	"context"
	"errors"
	"log/slog"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/di"
	"github.com/Octophyn/graft/web"
)

// Module provides Config (section "grpc") and the *Server component. Declare
// services from any module:
//
//	graft.Invoke(func(s *rpc.Server, users *Users) {
//	    svc := s.Service("users.v1.Users")
//	    rpc.Unary(svc, "Get", rpc.Method[*pb.GetUserRequest, *pb.User]{ Run: users.Get })
//	})
//
// Install it after the modules whose components the services use, like
// web.Module(). With security.Module() installed, methods that declare Auth are
// authenticated by the same configuration as the HTTP endpoints.
func Module() graft.Module {
	return graft.NewModule("rpc",
		graft.ProvideConfig[Config]("grpc"),
		graft.Provide(func(cfg Config, log *slog.Logger, app *graft.App, info graft.Info) (*Server, error) {
			return NewServer(cfg, log.With("component", "grpc"), app, info)
		}),
		graft.Invoke(func(s *Server, app *graft.App) {
			if r, err := di.Get[*web.Router](app.Container()); err == nil {
				s.router = r // the guard installed on the router protects gRPC too
			}
		}),
	)
}

// HealthName implements graft.HealthChecker.
func (s *Server) HealthName() string { return "grpc" }

// HealthCheck implements graft.HealthChecker: the server must have started and
// not failed.
func (s *Server) HealthCheck(_ context.Context) error {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		return errNotStarted
	}
	select {
	case err := <-s.serveErr:
		s.serveErr <- err // keep reporting it
		return err
	default:
		return nil
	}
}

// Metrics implements graft.MetricsSource.
func (s *Server) Metrics() []graft.MetricSample { return s.metrics.Metrics() }

var errNotStarted = errors.New("grpc server has not started")
