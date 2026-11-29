package rpc

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Authenticated declares that any authenticated caller may call the method.
func Authenticated() *web.AuthSpec { return web.Authenticated() }

// Scopes declares required scopes or roles; the security module enforces them.
func Scopes(s ...string) *web.AuthSpec { return web.Scopes(s...) }

// Access is the access declaration of a whole service registered from generated
// stubs (see Server.Register). Typed methods declare their own.
type Access struct {
	Auth   *web.AuthSpec
	Public bool
	Tenant web.TenantMode
}

type streamKind int

const (
	kindUnary streamKind = iota
	kindServerStream
	kindClientStream
	kindBidi
)

// methodInfo is what the server knows about one method.
type methodInfo struct {
	service, name, full string
	kind                streamKind
	summary             string
	auth                *web.AuthSpec
	public              bool
	tenant              web.TenantMode
	timeout             time.Duration
	fails               []*errs.Error
	in, out             protoreflect.MessageDescriptor // nil for services from generated stubs
}

func (m *methodInfo) label() string { return m.service + "/" + m.name }

// Service groups the typed methods of one gRPC service, e.g. "users.v1.Users".
// Declare methods with Unary, ServerStream, ClientStream and Bidi.
type Service struct {
	s       *Server
	name    string
	methods []*methodInfo
	unary   []grpc.MethodDesc
	streams []grpc.StreamDesc
}

// Service returns the service with this fully qualified name ("package.Service"),
// creating it on first use. Methods must be declared before the server starts.
func (s *Server) Service(name string) *Service {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		panic("rpc: services must be declared before the server starts")
	}
	if !strings.Contains(name, ".") || strings.HasSuffix(name, ".") || strings.ContainsAny(name, "/ ") {
		panic(fmt.Sprintf("rpc: service name %q must be a fully qualified protobuf name such as \"users.v1.Users\"", name))
	}
	if sv := s.services[name]; sv != nil {
		return sv
	}
	for _, g := range s.generated {
		if g.desc.ServiceName == name {
			panic(fmt.Sprintf("rpc: service %q is already registered from generated stubs", name))
		}
	}
	sv := &Service{s: s, name: name}
	s.services[name] = sv
	s.order = append(s.order, name)
	return sv
}

func (sv *Service) add(m *methodInfo) {
	sv.s.mu.Lock()
	defer sv.s.mu.Unlock()
	if sv.s.started {
		panic("rpc: methods must be declared before the server starts")
	}
	if m.name == "" || strings.ContainsAny(m.name, "/ .") {
		panic(fmt.Sprintf("rpc: invalid method name %q in service %s", m.name, sv.name))
	}
	m.service, m.full = sv.name, "/"+sv.name+"/"+m.name
	if _, dup := sv.s.methods[m.full]; dup {
		panic(fmt.Sprintf("rpc: method %s declared twice", m.full))
	}
	sv.s.methods[m.full] = m
	sv.methods = append(sv.methods, m)
}

// newMsg returns a new empty message of type M (a generated message pointer such
// as *pb.GetRequest), without reflection on the hot path beyond protobuf's own.
func newMsg[M proto.Message]() M {
	var zero M
	return zero.ProtoReflect().New().Interface().(M)
}

func descriptorOf[M proto.Message]() protoreflect.MessageDescriptor {
	var zero M
	return zero.ProtoReflect().Descriptor()
}

func need(what string, ok bool) {
	if !ok {
		panic("rpc: " + what)
	}
}

// ---- unary

// Method declares a unary method. Req and Res are generated protobuf message
// pointers (protoc-gen-go output; no gRPC plugin is needed).
//
//	rpc.Unary(users, "Get", rpc.Method[*pb.GetUserRequest, *pb.User]{
//	    Summary: "Fetch a user",
//	    Auth:    rpc.Authenticated(),
//	    Fails:   []*errs.Error{ErrUserNotFound},
//	    Run:     func(ctx context.Context, in *pb.GetUserRequest) (*pb.User, error) { ... },
//	})
//
// Return *errs.Error values: they become the right gRPC status, with the stable
// code in an ErrorInfo detail that clients read back with AsError.
type Method[Req, Res proto.Message] struct {
	Summary string
	Run     func(ctx context.Context, in Req) (Res, error)
	// Fails lists the typed errors the method can return (documentation and
	// clients; not enforced).
	Fails []*errs.Error
	// Auth requires an authenticated caller (and scopes). Without Auth or Public
	// the method is subject only to what the guard decides for anonymous callers.
	Auth *web.AuthSpec
	// Public documents that the method is deliberately open.
	Public bool
	// Tenant says whether the method is tenant-scoped (web.TenantRequired,
	// TenantOptional or TenantNone); enforced by the tenancy module, which uses
	// the "x-tenant" metadata key (the configured header name) to name the tenant.
	Tenant web.TenantMode
	// Timeout bounds each call (0: only the caller's deadline).
	Timeout time.Duration
}

// Unary registers a unary method.
func Unary[Req, Res proto.Message](sv *Service, name string, m Method[Req, Res]) {
	need(fmt.Sprintf("%s.%s: Method.Run is nil", sv.name, name), m.Run != nil)
	mi := &methodInfo{name: name, kind: kindUnary, summary: m.Summary, auth: m.Auth, public: m.Public, tenant: m.Tenant, timeout: m.Timeout,
		fails: m.Fails, in: descriptorOf[Req](), out: descriptorOf[Res]()}
	sv.add(mi)
	sv.unary = append(sv.unary, grpc.MethodDesc{MethodName: name, Handler: func(_ any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
		in := newMsg[Req]()
		if err := dec(in); err != nil {
			return nil, err
		}
		call := func(ctx context.Context, req any) (any, error) {
			res, err := m.Run(ctx, req.(Req))
			if err != nil {
				return nil, err
			}
			if any(res) == nil || isNilMessage(res) {
				return newMsg[Res](), nil // a nil result is an empty message, not a marshalling failure
			}
			return res, nil
		}
		if ic == nil {
			return call(ctx, in)
		}
		return ic(ctx, in, &grpc.UnaryServerInfo{FullMethod: mi.full}, call)
	}})
}

func isNilMessage(m proto.Message) bool { return m == nil || !m.ProtoReflect().IsValid() }

// ---- server streaming

// ServerStreamMethod declares a method that answers one request with a stream.
// send returns an error when the client has gone; Run should return then.
type ServerStreamMethod[Req, Res proto.Message] struct {
	Summary string
	Run     func(ctx context.Context, in Req, send func(Res) error) error
	Fails   []*errs.Error
	Auth    *web.AuthSpec
	Public  bool
	Tenant  web.TenantMode
	Timeout time.Duration // bounds the whole stream
}

// ServerStream registers a server-streaming method.
func ServerStream[Req, Res proto.Message](sv *Service, name string, m ServerStreamMethod[Req, Res]) {
	need(fmt.Sprintf("%s.%s: ServerStreamMethod.Run is nil", sv.name, name), m.Run != nil)
	mi := &methodInfo{name: name, kind: kindServerStream, summary: m.Summary, auth: m.Auth, public: m.Public, tenant: m.Tenant, timeout: m.Timeout,
		fails: m.Fails, in: descriptorOf[Req](), out: descriptorOf[Res]()}
	sv.add(mi)
	sv.streams = append(sv.streams, grpc.StreamDesc{StreamName: name, ServerStreams: true, Handler: func(_ any, ss grpc.ServerStream) error {
		in := newMsg[Req]()
		if err := ss.RecvMsg(in); err != nil {
			return err
		}
		return m.Run(ss.Context(), in, func(r Res) error { return ss.SendMsg(r) })
	}})
}

// ---- client streaming

// ClientStreamMethod declares a method that reads a stream of requests and
// answers once. recv returns io.EOF when the client is done.
type ClientStreamMethod[Req, Res proto.Message] struct {
	Summary string
	Run     func(ctx context.Context, recv func() (Req, error)) (Res, error)
	Fails   []*errs.Error
	Auth    *web.AuthSpec
	Public  bool
	Tenant  web.TenantMode
	Timeout time.Duration
}

// ClientStream registers a client-streaming method.
func ClientStream[Req, Res proto.Message](sv *Service, name string, m ClientStreamMethod[Req, Res]) {
	need(fmt.Sprintf("%s.%s: ClientStreamMethod.Run is nil", sv.name, name), m.Run != nil)
	mi := &methodInfo{name: name, kind: kindClientStream, summary: m.Summary, auth: m.Auth, public: m.Public, tenant: m.Tenant, timeout: m.Timeout,
		fails: m.Fails, in: descriptorOf[Req](), out: descriptorOf[Res]()}
	sv.add(mi)
	sv.streams = append(sv.streams, grpc.StreamDesc{StreamName: name, ClientStreams: true, Handler: func(_ any, ss grpc.ServerStream) error {
		recv := func() (Req, error) {
			in := newMsg[Req]()
			if err := ss.RecvMsg(in); err != nil {
				var zero Req
				return zero, err // io.EOF at the end of the stream
			}
			return in, nil
		}
		res, err := m.Run(ss.Context(), recv)
		if err != nil {
			return err
		}
		if isNilMessage(res) {
			res = newMsg[Res]()
		}
		return ss.SendMsg(res)
	}})
}

// ---- bidirectional streaming

// BidiMethod declares a method where both sides stream. recv returns io.EOF when
// the client is done sending.
type BidiMethod[Req, Res proto.Message] struct {
	Summary string
	Run     func(ctx context.Context, recv func() (Req, error), send func(Res) error) error
	Fails   []*errs.Error
	Auth    *web.AuthSpec
	Public  bool
	Tenant  web.TenantMode
	Timeout time.Duration
}

// Bidi registers a bidirectional-streaming method.
func Bidi[Req, Res proto.Message](sv *Service, name string, m BidiMethod[Req, Res]) {
	need(fmt.Sprintf("%s.%s: BidiMethod.Run is nil", sv.name, name), m.Run != nil)
	mi := &methodInfo{name: name, kind: kindBidi, summary: m.Summary, auth: m.Auth, public: m.Public, tenant: m.Tenant, timeout: m.Timeout,
		fails: m.Fails, in: descriptorOf[Req](), out: descriptorOf[Res]()}
	sv.add(mi)
	sv.streams = append(sv.streams, grpc.StreamDesc{StreamName: name, ClientStreams: true, ServerStreams: true, Handler: func(_ any, ss grpc.ServerStream) error {
		recv := func() (Req, error) {
			in := newMsg[Req]()
			if err := ss.RecvMsg(in); err != nil {
				var zero Req
				return zero, err
			}
			return in, nil
		}
		return m.Run(ss.Context(), recv, func(r Res) error { return ss.SendMsg(r) })
	}})
}

var _ = io.EOF
