package rpc

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/Octophyn/graft"
)

// healthServer implements grpc.health.v1.Health on top of the application's
// readiness: SERVING once it is started and every graft.HealthChecker in the
// container passes, NOT_SERVING while starting, failing, or shutting down.
type healthServer struct {
	healthpb.UnimplementedHealthServer
	s *Server

	stopping atomic.Bool
	stopOnce sync.Once
	stop     chan struct{}

	mu     sync.Mutex
	at     time.Time
	cached bool
}

func newHealthServer(s *Server) *healthServer { return &healthServer{s: s, stop: make(chan struct{})} }

func (s *Server) registerHealth() { healthpb.RegisterHealthServer(s.gs, s.health) }

// shutdown makes the service report NOT_SERVING at once and ends Watch streams,
// so load balancers stop sending calls while the drain proceeds.
func (h *healthServer) shutdown() {
	h.stopping.Store(true)
	h.stopOnce.Do(func() { close(h.stop) })
}

func (h *healthServer) serving(ctx context.Context) bool {
	if h.stopping.Load() || h.s.app == nil || !h.s.app.Ready() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if time.Since(h.at) < time.Second { // probes must not hammer the dependencies
		return h.cached
	}
	ok := true
	var wg sync.WaitGroup
	var bad atomic.Bool
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, inst := range h.s.app.Container().Instances() {
		if c, isChecker := inst.(graft.HealthChecker); isChecker {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.HealthCheck(cctx); err != nil {
					bad.Store(true)
				}
			}()
		}
	}
	wg.Wait()
	ok = !bad.Load()
	h.cached, h.at = ok, time.Now()
	return ok
}

func (h *healthServer) known(service string) bool {
	if service == "" {
		return true
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if _, ok := h.s.services[service]; ok {
		return true
	}
	for _, g := range h.s.generated {
		if g.desc.ServiceName == service {
			return true
		}
	}
	return false
}

func (h *healthServer) status(ctx context.Context) healthpb.HealthCheckResponse_ServingStatus {
	if h.serving(ctx) {
		return healthpb.HealthCheckResponse_SERVING
	}
	return healthpb.HealthCheckResponse_NOT_SERVING
}

// Check implements healthpb.HealthServer.
func (h *healthServer) Check(ctx context.Context, req *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	if !h.known(req.GetService()) {
		return nil, status.Error(codes.NotFound, "unknown service")
	}
	return &healthpb.HealthCheckResponse{Status: h.status(ctx)}, nil
}

// Watch implements healthpb.HealthServer: the current status, then every change.
func (h *healthServer) Watch(req *healthpb.HealthCheckRequest, stream healthpb.Health_WatchServer) error {
	if !h.known(req.GetService()) {
		return stream.Send(&healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVICE_UNKNOWN})
	}
	last := h.status(stream.Context())
	if err := stream.Send(&healthpb.HealthCheckResponse{Status: last}); err != nil {
		return err
	}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-h.stop:
			// Tell the watcher, then end the stream so the drain is not held up by it.
			return stream.Send(&healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_NOT_SERVING})
		case <-t.C:
			if cur := h.status(stream.Context()); cur != last {
				last = cur
				if err := stream.Send(&healthpb.HealthCheckResponse{Status: cur}); err != nil {
					return err
				}
			}
		}
	}
}
