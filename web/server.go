package web

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Server is the HTTP server component. It implements graft.Starter,
// graft.Stopper and graft.Runner-style failure reporting.
type Server struct {
	cfg    Config
	router *Router
	log    *slog.Logger
	srv    *http.Server
	ln     net.Listener
	done   chan struct{}
}

// NewServer builds a server for the router.
//
// Experimental: the parameters follow what the module wires together and may change in a minor release; use Module.
func NewServer(cfg Config, router *Router, log *slog.Logger) *Server {
	return &Server{cfg: cfg, router: router, log: log}
}

// Addr returns the bound address once started (useful with port 0).
func (s *Server) Addr() string {
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// Start binds the port (so bind errors fail startup) and serves in the
// background.
func (s *Server) Start(ctx context.Context) error {
	if open := s.router.unguarded(); len(open) > 0 {
		return fmt.Errorf("endpoints declare Auth but no security module is installed to enforce it: %s (install security.Module(), or remove the declaration)", strings.Join(open, ", "))
	}
	if s.cfg.Disabled {
		s.log.Info("http server disabled (server.disabled): handlers are served in-process only", "routes", len(s.router.Routes()))
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port)))
	if err != nil {
		return err
	}
	if s.cfg.MaxConnections > 0 {
		ln = newLimitListener(ln, s.cfg.MaxConnections)
	}
	s.ln = ln
	handler := s.router.Handler()
	if s.cfg.HSTS.Enabled {
		handler = hsts(s.cfg.HSTS, handler)
	}
	s.srv = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: s.cfg.ReadHeaderTimeout,
		ReadTimeout:       s.cfg.ReadTimeout,
		WriteTimeout:      s.cfg.WriteTimeout,
		IdleTimeout:       s.cfg.IdleTimeout,
		MaxHeaderBytes:    s.cfg.MaxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
	s.srv.RegisterOnShutdown(s.router.core.beginClosing) // streams and sessions end, so the drain is not held up by them
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("http server failed", "error", err)
		}
	}()
	s.log.Info("http server listening", "addr", ln.Addr().String(), "routes", len(s.router.Routes()))
	return nil
}

// Stop drains: optional delay (so load balancers see "not ready"), then
// graceful shutdown bounded by ctx; connections still open at the deadline
// are closed.
func (s *Server) Stop(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	if d := s.cfg.ShutdownDelay; d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
		}
	}
	err := s.srv.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		_ = s.srv.Close()
	}
	<-s.done
	// WebSocket connections are taken over from the HTTP server, so Shutdown does
	// not wait for them: give them a chance to say goodbye.
	s.router.core.beginClosing()
	if werr := s.router.core.waitStreams(ctx); werr != nil && err == nil {
		err = werr
	}
	return err
}
