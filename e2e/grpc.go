package e2e

// gRPC (graft/rpc).
//
// Methods are typed Go declarations, like HTTP endpoints: a request type, a
// response type, a Run function, and the same declarations (Auth, Fails,
// Timeout). Messages here are protobuf well-known types so the sample needs no
// protoc; in a real service they are the messages protoc-gen-go generates from
// your .proto (no gRPC plugin needed).
//
// What the module does for every call, with no code here:
//   - request id and W3C trace context continue from the caller, so a gRPC call
//     made from an HTTP handler is one trace (see /api/v1/samples/rpc/greet);
//   - errors.Error values become the right gRPC status, carrying their stable
//     code, and come back to a Go client as the same *errs.Error;
//   - Auth declarations are enforced by the security module (the same JWTs and
//     scopes as the HTTP API): pass "authorization: Bearer <token>" as metadata;
//   - panics, timeouts, metrics (/metrics: rpc_server_*) and the access log;
//   - grpc.health.v1.Health follows the app's readiness, and in dev gRPC
//     reflection lists the services.

import (
	"context"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/rpc"
	"github.com/Octophyn/graft/web"
)

const greeterService = "e2e.v1.Greeter"

var errNameRequired = errs.BadRequest("NAME_REQUIRED", "name is required")

// loopback connects the sample's HTTP handler to this very server, lazily
// (the server is not listening yet when handlers are registered).
type loopback struct {
	srv  *rpc.Server
	once sync.Once
	conn *grpc.ClientConn
	err  error
}

func (l *loopback) get() (*grpc.ClientConn, error) {
	l.once.Do(func() { l.conn, l.err = l.srv.Conn() })
	return l.conn, l.err
}

type RpcGreetReq struct{ Name web.Query[string] }

func (r *RpcGreetReq) Fields() []web.Decl {
	return []web.Decl{web.QueryParam(&r.Name).Default("world").Doc("Who to greet")}
}

type RpcGreetRes struct {
	Message string `json:"message"`
	Via     string `json:"via"`
}

func GrpcSampleModule() graft.Module {
	return graft.NewModule("samples-grpc",
		graft.Invoke(func(s *rpc.Server, g *Greeter, r *web.Router) {
			svc := s.Service(greeterService)

			rpc.Unary(svc, "Greet", rpc.Method[*wrapperspb.StringValue, *wrapperspb.StringValue]{
				Summary: "Greet someone", Public: true, Fails: []*errs.Error{errNameRequired},
				Run: func(_ context.Context, in *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
					if strings.TrimSpace(in.Value) == "" {
						return nil, errNameRequired
					}
					return wrapperspb.String(g.Greet(in.Value)), nil
				},
			})

			// A server stream: send returns an error when the client has gone.
			rpc.ServerStream(svc, "Countdown", rpc.ServerStreamMethod[*wrapperspb.Int32Value, *wrapperspb.Int32Value]{
				Summary: "Count down from n to 1", Public: true,
				Run: func(ctx context.Context, in *wrapperspb.Int32Value, send func(*wrapperspb.Int32Value) error) error {
					for i := in.Value; i > 0; i-- {
						if err := send(wrapperspb.Int32(i)); err != nil {
							return err
						}
					}
					return nil
				},
			})

			// Auth is enforced by the security module, exactly as for HTTP.
			rpc.Unary(svc, "Whoami", rpc.Method[*emptypb.Empty, *wrapperspb.StringValue]{
				Summary: "The authenticated caller", Auth: rpc.Authenticated(),
				Run: func(ctx context.Context, _ *emptypb.Empty) (*wrapperspb.StringValue, error) {
					id, _ := graft.IdentityFrom(ctx)
					return wrapperspb.String(id.Subject), nil
				},
			})
			rpc.Unary(svc, "Audit", rpc.Method[*emptypb.Empty, *wrapperspb.StringValue]{
				Summary: "Needs the reports:read scope", Auth: rpc.Scopes("reports:read"),
				Run: func(ctx context.Context, _ *emptypb.Empty) (*wrapperspb.StringValue, error) {
					id, _ := graft.IdentityFrom(ctx)
					return wrapperspb.String("audit log for " + id.Subject), nil
				},
			})

			// Tenancy applies to gRPC too: the tenant comes from the login's claim or the
			// "x-tenant" metadata, and the method declares that it needs one.
			rpc.Unary(svc, "WhoseTenant", rpc.Method[*emptypb.Empty, *wrapperspb.StringValue]{
				Summary: "The tenant this call acts in", Public: true, Tenant: web.TenantRequired,
				Run: func(ctx context.Context, _ *emptypb.Empty) (*wrapperspb.StringValue, error) {
					return wrapperspb.String(graft.TenantFrom(ctx)), nil
				},
			})

			// An HTTP endpoint that calls the service above through the typed client:
			// one request becomes a server span, a client span and a gRPC server span in one trace.
			lb := &loopback{srv: s}
			web.Get(r.Group("/api/v1/samples"), "/rpc/greet", web.Endpoint[RpcGreetReq, RpcGreetRes]{
				Name: "samples.rpc_greet", Summary: "HTTP handler that calls a gRPC service through the typed client", Tags: []string{"samples"},
				Fails: []*errs.Error{errNameRequired},
				Run: func(ctx context.Context, in RpcGreetReq) (RpcGreetRes, error) {
					conn, err := lb.get()
					if err != nil {
						return RpcGreetRes{}, err
					}
					greet := rpc.Call[*wrapperspb.StringValue, *wrapperspb.StringValue](conn, greeterService, "Greet", rpc.Idempotent())
					out, err := greet(ctx, wrapperspb.String(in.Name.Value))
					if err != nil {
						return RpcGreetRes{}, err // a remote *errs.Error is handled like a local one
					}
					return RpcGreetRes{Message: out.Value, Via: "grpc"}, nil
				},
			})
		}),
	)
}
