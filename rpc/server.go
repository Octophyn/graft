package rpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

type generatedService struct {
	desc   *grpc.ServiceDesc
	impl   any
	access Access
}

type guardBox struct{ g web.Guard }

// Server is the gRPC server component. It starts after the modules registered
// before it, serves the declared services behind the same interceptors
// (request id, tracing, metrics, access log, panic recovery, error mapping,
// authentication, timeouts), the standard health service and, in dev,
// reflection, and drains in-flight calls on shutdown.
type Server struct {
	cfg  Config
	log  *slog.Logger
	app  *graft.App
	info graft.Info
	gs   *grpc.Server

	mu        sync.Mutex
	started   bool
	services  map[string]*Service
	order     []string
	generated []generatedService
	methods   map[string]*methodInfo // by full method name, fixed once started

	explicit atomic.Pointer[guardBox]
	router   *web.Router // optional: the guard installed by the security module
	metrics  *Metrics
	health   *healthServer

	lis      net.Listener
	mem      *bufconn.Listener
	conns    []*grpc.ClientConn
	creds    credentials.TransportCredentials
	own      *protoregistry.Files // descriptors synthesised for typed services (reflection)
	serveErr chan error
}

// NewServer builds the server. Prefer Module, which wires it into the
// application; NewServer is for tests and unusual setups.
func NewServer(cfg Config, log *slog.Logger, app *graft.App, info graft.Info) (*Server, error) {
	s := &Server{cfg: cfg, log: log, app: app, info: info, services: map[string]*Service{}, methods: map[string]*methodInfo{},
		metrics: newMetrics(), own: new(protoregistry.Files), serveErr: make(chan error, 1)}
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(cfg.MaxRecvBytes),
		grpc.MaxSendMsgSize(cfg.MaxSendBytes),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: cfg.KeepaliveTime, Timeout: cfg.KeepaliveTimeout}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: cfg.KeepaliveMinTime, PermitWithoutStream: true}),
		grpc.ChainUnaryInterceptor(s.unaryInterceptor),
		grpc.ChainStreamInterceptor(s.streamInterceptor),
	}
	if cfg.MaxHeaderBytes > 0 {
		opts = append(opts, grpc.MaxHeaderListSize(uint32(cfg.MaxHeaderBytes)))
	}
	if cfg.MaxConcurrentStreams > 0 {
		opts = append(opts, grpc.MaxConcurrentStreams(uint32(cfg.MaxConcurrentStreams)))
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, errors.New("grpc: tls_cert and tls_key must be set together")
	}
	if cfg.TLSCert != "" {
		tc, err := tlsConfig(cfg)
		if err != nil {
			return nil, err
		}
		s.creds = credentials.NewTLS(tc)
		opts = append(opts, grpc.Creds(s.creds))
	} else if cfg.TLSClientCA != "" {
		return nil, errors.New("grpc: tls_client_ca needs tls_cert and tls_key")
	}
	s.gs = grpc.NewServer(opts...)
	s.health = newHealthServer(s)
	return s, nil
}

func tlsConfig(cfg Config) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		return nil, fmt.Errorf("grpc: loading the TLS key pair: %w", err)
	}
	tc := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	if cfg.TLSClientCA != "" {
		pem, err := os.ReadFile(cfg.TLSClientCA)
		if err != nil {
			return nil, fmt.Errorf("grpc: reading tls_client_ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("grpc: tls_client_ca holds no certificates")
		}
		tc.ClientCAs, tc.ClientAuth = pool, tls.RequireAndVerifyClientCert
	}
	return tc, nil
}

// SetGuard installs the guard that authenticates calls. By default the guard
// the security module installed on the web router is used, so one configuration
// protects HTTP and gRPC alike.
func (s *Server) SetGuard(g web.Guard) { s.explicit.Store(&guardBox{g}) }

// authenticates reports whether something can authenticate callers: a guard set
// on the server, or the security module's on the router (layers around it, such
// as tenancy, do not count).
func (s *Server) authenticates() bool {
	if b := s.explicit.Load(); b != nil && b.g != nil {
		return true
	}
	return s.router != nil && s.router.Authenticates()
}

func (s *Server) loadGuard() web.Guard {
	if b := s.explicit.Load(); b != nil {
		return b.g
	}
	if s.router != nil {
		return s.router.Guard()
	}
	return nil
}

// Register adds a service from generated stubs (protoc-gen-go-grpc output):
//
//	rpc.RegisterGenerated(srv, &pb.Users_ServiceDesc, impl, rpc.Access{Auth: rpc.Authenticated()})
//
// It gets the same interceptors; the access declaration applies to every method.
func (s *Server) RegisterGenerated(desc *grpc.ServiceDesc, impl any, access Access) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		panic("rpc: services must be registered before the server starts")
	}
	if _, dup := s.services[desc.ServiceName]; dup {
		panic(fmt.Sprintf("rpc: service %q is already declared with typed methods", desc.ServiceName))
	}
	for _, g := range s.generated {
		if g.desc.ServiceName == desc.ServiceName {
			panic(fmt.Sprintf("rpc: service %q registered twice", desc.ServiceName))
		}
	}
	s.generated = append(s.generated, generatedService{desc, impl, access})
	add := func(name string, kind streamKind) {
		full := "/" + desc.ServiceName + "/" + name
		s.methods[full] = &methodInfo{service: desc.ServiceName, name: name, full: full, kind: kind, auth: access.Auth, public: access.Public, tenant: access.Tenant}
	}
	for _, m := range desc.Methods {
		add(m.MethodName, kindUnary)
	}
	for _, st := range desc.Streams {
		switch {
		case st.ClientStreams && st.ServerStreams:
			add(st.StreamName, kindBidi)
		case st.ClientStreams:
			add(st.StreamName, kindClientStream)
		default:
			add(st.StreamName, kindServerStream)
		}
	}
}

// Start registers the services and begins serving. Endpoints that declare Auth
// when no guard is installed make startup fail: they would otherwise be open.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("grpc: server already started")
	}
	if !s.authenticates() {
		var open []string
		for _, m := range s.methods {
			if m.auth != nil {
				open = append(open, m.label())
			}
		}
		if len(open) > 0 {
			return fmt.Errorf("grpc methods declare Auth but no security module is installed to enforce it: %s (install security.Module(), or remove the declaration)", strings.Join(sortedStrings(open), ", "))
		}
	}
	for _, name := range s.order {
		sv := s.services[name]
		if len(sv.unary)+len(sv.streams) == 0 {
			continue
		}
		s.gs.RegisterService(&grpc.ServiceDesc{ServiceName: name, HandlerType: (*any)(nil), Methods: sv.unary, Streams: sv.streams, Metadata: "graft"}, struct{}{})
	}
	for _, g := range s.generated {
		s.gs.RegisterService(g.desc, g.impl)
	}
	if s.cfg.Health {
		s.registerHealth()
	}
	if s.reflectionOn() {
		s.registerReflection()
	}
	s.started = true

	var lis net.Listener
	if s.cfg.Disabled {
		s.mem = bufconn.Listen(1 << 20)
		lis = s.mem
	} else {
		l, err := net.Listen("tcp", net.JoinHostPort(s.cfg.Host, fmt.Sprint(s.cfg.Port)))
		if err != nil {
			return err
		}
		s.lis, lis = l, l
	}
	go func() {
		if err := s.gs.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			s.log.Error("grpc server failed", "error", err)
			select {
			case s.serveErr <- err:
			default:
			}
		}
	}()
	if s.cfg.Disabled {
		s.log.Info("grpc server disabled (grpc.disabled): serving in-process connections only", "methods", len(s.methods))
	} else {
		s.log.Info("grpc server listening", "addr", s.lis.Addr().String(), "services", len(s.services)+len(s.generated), "methods", len(s.methods),
			"tls", s.creds != nil, "reflection", s.reflectionOn())
	}
	return nil
}

// Stop drains in-flight calls (health reports NOT_SERVING at once so load
// balancers stop sending new ones) and force-stops at the shutdown timeout.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	conns := s.conns
	s.mu.Unlock()
	s.health.shutdown()
	done := make(chan struct{})
	go func() { s.gs.GracefulStop(); close(done) }()
	timeout := time.NewTimer(s.cfg.ShutdownTimeout)
	defer timeout.Stop()
	var err error
	select {
	case <-done:
	case <-timeout.C:
		s.gs.Stop()
		<-done
		err = fmt.Errorf("grpc: in-flight calls did not finish within %s and were cancelled", s.cfg.ShutdownTimeout)
	case <-ctx.Done():
		s.gs.Stop()
		<-done
		err = ctx.Err()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	return err
}

// Addr returns the listening address ("" when disabled or not started).
func (s *Server) Addr() string {
	if s.lis == nil {
		return ""
	}
	return s.lis.Addr().String()
}

// Methods lists the declared methods ("/pkg.Service/Method"), for diagnostics.
func (s *Server) Methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.methods))
	for k := range s.methods {
		out = append(out, k)
	}
	return sortedStrings(out)
}

// Conn returns a client connection to this server that carries Graft's client
// behaviour (request id and trace propagation, default deadline). When the
// server is disabled it connects in-process, with no network at all, which is
// what tests use. It is closed with the server.
func (s *Server) Conn(opts ...DialOption) (*grpc.ClientConn, error) {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		return nil, errors.New("grpc: the server has not started")
	}
	var c *grpc.ClientConn
	var err error
	switch {
	case s.mem != nil:
		c, err = Dial("passthrough:///graft-inproc", append(opts, WithGRPCOptions(grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return s.mem.DialContext(ctx)
		})))...)
	case s.creds != nil:
		return nil, errors.New("grpc: this server uses TLS; connect with rpc.Dial and rpc.WithTLS")
	default:
		c, err = Dial(s.lis.Addr().String(), opts...)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.conns = append(s.conns, c)
	s.mu.Unlock()
	return c, nil
}

func (s *Server) reflectionOn() bool {
	switch s.cfg.Reflection {
	case "on":
		return true
	case "off":
		return false
	}
	return graft.DevMode() || s.info.Profile == "dev" || s.info.Profile == "test"
}

var _ = insecure.NewCredentials
