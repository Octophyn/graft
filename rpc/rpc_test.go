package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/resilience"
	"github.com/Octophyn/graft/tracetest"
	"github.com/Octophyn/graft/web"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var ErrNoUser = errs.NotFound("USER_NOT_FOUND", "no such user")

type (
	str = *wrapperspb.StringValue
	i32 = *wrapperspb.Int32Value
)

func msg(v string) str { return wrapperspb.String(v) }
func num(v int32) i32  { return wrapperspb.Int32(v) }

// harness is a started application with an rpc server serving in-process.
type harness struct {
	app  *graft.App
	srv  *Server
	conn *grpc.ClientConn
}

func start(t *testing.T, cfg map[string]any, declare func(*Server), extra ...graft.Option) *harness {
	t.Helper()
	m := map[string]any{"grpc": map[string]any{"disabled": true}}
	for k, v := range cfg {
		m[k] = v
	}
	var srv *Server
	opts := append([]graft.Option{graft.WithLogger(quiet), graft.Profile("test"), graft.WithConfig(config.FromMap(m)), Module(),
		graft.NewModule("test", graft.Invoke(func(s *Server) { srv = s; declare(s) }))}, extra...)
	app, err := graft.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	conn, err := srv.Conn()
	if err != nil && !strings.Contains(err.Error(), "uses TLS") { // a TLS server needs the caller to say how to trust it
		t.Fatal(err)
	}
	return &harness{app, srv, conn}
}

func greeter(s *Server) *Service {
	svc := s.Service("demo.v1.Greeter")
	Unary(svc, "Greet", Method[str, str]{Summary: "Say hello", Run: func(ctx context.Context, in str) (str, error) {
		return s_(ctx, "hello "+in.Value), nil
	}})
	return svc
}

func s_(_ context.Context, v string) str { return wrapperspb.String(v) }

func TestUnaryCallThroughTheTypedClient(t *testing.T) {
	h := start(t, nil, func(s *Server) { greeter(s) })
	greet := Call[str, str](h.conn, "demo.v1.Greeter", "Greet")
	got, err := greet(context.Background(), msg("ada"))
	if err != nil || got.Value != "hello ada" {
		t.Fatalf("%v %v", got, err)
	}
	if !strings.Contains(strings.Join(h.srv.Methods(), ","), "/demo.v1.Greeter/Greet") {
		t.Fatal(h.srv.Methods())
	}
	// the request id the server uses comes back in the headers
	var hdr metadata.MD
	_, err = greet(context.Background(), msg("x"), grpc.Header(&hdr))
	if err != nil || len(hdr.Get(requestIDKey)) != 1 || len(hdr.Get(requestIDKey)[0]) != 16 {
		t.Fatalf("a generated request id is returned: %v %v", hdr, err)
	}
	// an unknown method is a normal gRPC Unimplemented
	_, err = Call[str, str](h.conn, "demo.v1.Greeter", "Nope")(context.Background(), msg("x"))
	if status.Code(errors.Unwrap(err)) != codes.Unimplemented || errs.From(err).Code != "UNIMPLEMENTED" {
		t.Fatalf("%v", err)
	}
}

func TestNilResultIsAnEmptyMessage(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		Unary(s.Service("demo.v1.Nil"), "Void", Method[*emptypb.Empty, *emptypb.Empty]{Run: func(context.Context, *emptypb.Empty) (*emptypb.Empty, error) { return nil, nil }})
	})
	if res, err := Call[*emptypb.Empty, *emptypb.Empty](h.conn, "demo.v1.Nil", "Void")(context.Background(), &emptypb.Empty{}); err != nil || res == nil {
		t.Fatalf("%v %v", res, err)
	}
}

func TestErrorsKeepTheirCodeAcrossTheWire(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		svc := s.Service("demo.v1.Errors")
		fail := func(err error) Method[str, str] {
			return Method[str, str]{Run: func(context.Context, str) (str, error) { return nil, err }}
		}
		Unary(svc, "NotFound", fail(ErrNoUser.With("id", 7)))
		Unary(svc, "Wrapped", fail(fmt.Errorf("loading: %w", ErrNoUser)))
		Unary(svc, "Plain", fail(errors.New("secret database password is hunter2")))
		Unary(svc, "Retryable", fail(errs.Unavailable("BUSY", "try again")))
		Unary(svc, "Timeout", fail(context.DeadlineExceeded))
		Unary(svc, "Grpc", fail(status.Error(codes.PermissionDenied, "nope")))
	})
	call := func(m string) error {
		_, err := Call[str, str](h.conn, "demo.v1.Errors", m)(context.Background(), msg("x"))
		return err
	}
	err := call("NotFound")
	e := errs.From(err)
	if !errors.Is(err, ErrNoUser) || e.Code != "USER_NOT_FOUND" || e.GRPCCode != int(codes.NotFound) || e.HTTPStatus != 404 || e.Message != "no such user" || e.Details["id"] != "7" {
		t.Fatalf("the stable code, status and details survive: %+v", e)
	}
	if !errors.Is(call("Wrapped"), ErrNoUser) {
		t.Fatal("wrapping does not hide the code")
	}
	plain := call("Plain")
	if strings.Contains(plain.Error(), "hunter2") || errs.From(plain).Code != "INTERNAL" {
		t.Fatalf("unexpected errors never leak: %v", plain)
	}
	if e := errs.From(call("Retryable")); !e.Retryable || e.Code != "BUSY" || e.GRPCCode != int(codes.Unavailable) {
		t.Fatalf("%+v", e)
	}
	if e := errs.From(call("Timeout")); e.GRPCCode != int(codes.DeadlineExceeded) || e.HTTPStatus != 504 {
		t.Fatalf("%+v", e)
	}
	if e := errs.From(call("Grpc")); e.Code != "PERMISSION_DENIED" || e.HTTPStatus != 403 {
		t.Fatalf("a plain gRPC status passes through, with a code derived from it: %+v", e)
	}
	if AsError(nil) != nil || AsError(io.EOF) != io.EOF {
		t.Fatal("errors that are not gRPC statuses are returned unchanged")
	}
}

func TestPanicsAreRecovered(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		svc := greeter(s)
		Unary(svc, "Boom", Method[str, str]{Run: func(context.Context, str) (str, error) { panic("kaboom") }})
	})
	_, err := Call[str, str](h.conn, "demo.v1.Greeter", "Boom")(context.Background(), msg("x"))
	if errs.From(err).Code != "INTERNAL" || strings.Contains(err.Error(), "kaboom") {
		t.Fatalf("%v", err)
	}
	if res, err := Call[str, str](h.conn, "demo.v1.Greeter", "Greet")(context.Background(), msg("still up")); err != nil || res.Value != "hello still up" {
		t.Fatalf("the server survives a panic: %v %v", res, err)
	}
}

func TestMethodTimeout(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		Unary(s.Service("demo.v1.Slow"), "Wait", Method[str, str]{Timeout: 50 * time.Millisecond, Run: func(ctx context.Context, in str) (str, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				return in, nil
			}
		}})
	})
	start := time.Now()
	_, err := Call[str, str](h.conn, "demo.v1.Slow", "Wait")(context.Background(), msg("x"))
	if errs.From(err).GRPCCode != int(codes.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

// ---- streaming

func TestStreamingMethods(t *testing.T) {
	var cancelled atomic.Bool
	h := start(t, nil, func(s *Server) {
		svc := s.Service("demo.v1.Streams")
		ServerStream(svc, "Countdown", ServerStreamMethod[i32, i32]{Run: func(ctx context.Context, in i32, send func(i32) error) error {
			for i := in.Value; i > 0; i-- {
				if err := send(num(i)); err != nil {
					return err
				}
			}
			return nil
		}})
		ServerStream(svc, "Forever", ServerStreamMethod[i32, i32]{Run: func(ctx context.Context, in i32, send func(i32) error) error {
			for i := int32(0); ; i++ {
				if err := send(num(i)); err != nil {
					cancelled.Store(true)
					return err
				}
				select {
				case <-ctx.Done():
					cancelled.Store(true)
					return ctx.Err()
				case <-time.After(5 * time.Millisecond):
				}
			}
		}})
		ClientStream(svc, "Sum", ClientStreamMethod[i32, i32]{Run: func(ctx context.Context, recv func() (i32, error)) (i32, error) {
			var total int32
			for {
				in, err := recv()
				if errors.Is(err, io.EOF) {
					return num(total), nil
				}
				if err != nil {
					return nil, err
				}
				total += in.Value
			}
		}})
		Bidi(svc, "Echo", BidiMethod[str, str]{Run: func(ctx context.Context, recv func() (str, error), send func(str) error) error {
			for {
				in, err := recv()
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
				if err := send(msg(strings.ToUpper(in.Value))); err != nil {
					return err
				}
			}
		}})
	})

	// server stream
	st, err := CallServerStream[i32, i32](h.conn, "demo.v1.Streams", "Countdown")(context.Background(), num(3))
	if err != nil {
		t.Fatal(err)
	}
	var got []int32
	for {
		m, err := st.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, m.Value)
	}
	if fmt.Sprint(got) != "[3 2 1]" {
		t.Fatal(got)
	}

	// client stream
	ctx := context.Background()
	cs, err := h.conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true}, "/demo.v1.Streams/Sum")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []int32{1, 2, 3, 4} {
		if err := cs.SendMsg(num(v)); err != nil {
			t.Fatal(err)
		}
	}
	_ = cs.CloseSend()
	sum := new(wrapperspb.Int32Value)
	if err := cs.RecvMsg(sum); err != nil || sum.Value != 10 {
		t.Fatalf("%v %v", sum, err)
	}

	// bidi
	bs, err := h.conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, "/demo.v1.Streams/Echo")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"a", "bb"} {
		_ = bs.SendMsg(msg(w))
		out := new(wrapperspb.StringValue)
		if err := bs.RecvMsg(out); err != nil || out.Value != strings.ToUpper(w) {
			t.Fatalf("%v %v", out, err)
		}
	}
	_ = bs.CloseSend()
	if err := bs.RecvMsg(new(wrapperspb.StringValue)); !errors.Is(err, io.EOF) {
		t.Fatalf("%v", err)
	}

	// a client that goes away stops the server-side handler
	cctx, cancel := context.WithCancel(ctx)
	fs, err := CallServerStream[i32, i32](h.conn, "demo.v1.Streams", "Forever")(cctx, num(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Recv(); err != nil {
		t.Fatal(err)
	}
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for !cancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !cancelled.Load() {
		t.Fatal("cancelling the client must cancel the handler's context")
	}
}

// ---- authentication

type fakeGuard struct{ calls atomic.Int32 }

// Authorize accepts "Bearer good" (scope read) and "Bearer admin" (scopes read, write).
func (g *fakeGuard) Authorize(r *http.Request, a web.Access) (*http.Request, error) {
	g.calls.Add(1)
	var id graft.Identity
	switch r.Header.Get("Authorization") {
	case "Bearer good":
		id = graft.Identity{Subject: "ada", Scopes: []string{"read"}}
	case "Bearer admin":
		id = graft.Identity{Subject: "root", Scopes: []string{"read", "write"}}
	}
	if a.Auth == nil {
		if id.Subject != "" {
			r = r.WithContext(graft.WithIdentity(r.Context(), id))
		}
		return r, nil
	}
	if id.Subject == "" {
		return r, errs.Unauthorized("UNAUTHENTICATED", "sign in first")
	}
	for _, sc := range a.Auth.Scopes {
		if !id.HasScope(sc) {
			return r, errs.Forbidden("MISSING_SCOPE", "needs scope "+sc)
		}
	}
	return r.WithContext(graft.WithIdentity(r.Context(), id)), nil
}

func TestAuthenticationThroughTheSharedGuard(t *testing.T) {
	g := &fakeGuard{}
	h := start(t, nil, func(s *Server) {
		s.SetGuard(g)
		svc := s.Service("demo.v1.Secure")
		who := func(ctx context.Context, _ *emptypb.Empty) (str, error) {
			id, ok := graft.IdentityFrom(ctx)
			if !ok {
				return s_(ctx, "anonymous"), nil
			}
			return s_(ctx, id.Subject), nil
		}
		Unary(svc, "Open", Method[*emptypb.Empty, str]{Public: true, Run: who})
		Unary(svc, "Whoami", Method[*emptypb.Empty, str]{Auth: Authenticated(), Run: who})
		Unary(svc, "Write", Method[*emptypb.Empty, str]{Auth: Scopes("write"), Run: who})
	})
	call := func(method, token string) (string, error) {
		ctx := context.Background()
		if token != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		}
		res, err := Call[*emptypb.Empty, str](h.conn, "demo.v1.Secure", method)(ctx, &emptypb.Empty{})
		if err != nil {
			return "", err
		}
		return res.Value, nil
	}
	if v, err := call("Open", ""); err != nil || v != "anonymous" {
		t.Fatalf("%q %v", v, err)
	}
	if v, err := call("Open", "good"); err != nil || v != "ada" {
		t.Fatalf("identity is available even on open methods: %q %v", v, err)
	}
	_, err := call("Whoami", "")
	if e := errs.From(err); e.Code != "UNAUTHENTICATED" || e.GRPCCode != int(codes.Unauthenticated) {
		t.Fatalf("%v", err)
	}
	if v, err := call("Whoami", "good"); err != nil || v != "ada" {
		t.Fatalf("%q %v", v, err)
	}
	if _, err := call("Write", "good"); errs.From(err).Code != "MISSING_SCOPE" || errs.From(err).GRPCCode != int(codes.PermissionDenied) {
		t.Fatalf("scopes are enforced: %v", err)
	}
	if v, err := call("Write", "admin"); err != nil || v != "root" {
		t.Fatalf("%q %v", v, err)
	}
	// health and reflection never need credentials, and are not shown to the guard
	before := g.calls.Load()
	if _, err := Health(h.conn, ""); err != nil {
		t.Fatal(err)
	}
	if g.calls.Load() != before {
		t.Fatal("health checks bypass the guard")
	}
}

func TestMethodsThatDeclareAuthRefuseToStartWithoutAGuard(t *testing.T) {
	var srv *Server
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{"grpc": map[string]any{"disabled": true}})), Module(),
		graft.NewModule("t", graft.Invoke(func(s *Server) {
			srv = s
			Unary(s.Service("demo.v1.Secure"), "Whoami", Method[*emptypb.Empty, str]{Auth: Authenticated(),
				Run: func(ctx context.Context, _ *emptypb.Empty) (str, error) { return s_(ctx, ""), nil }})
		})))
	if err != nil {
		t.Fatal(err)
	}
	err = app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "demo.v1.Secure/Whoami") || !strings.Contains(err.Error(), "no security module") {
		t.Fatalf("fail closed, naming the method: %v", err)
	}
	_ = srv
}

// ---- tracing, request ids, metrics

func TestTraceAndRequestIDFlowFromClientToServer(t *testing.T) {
	rec := tracetest.Install(t)
	var seenRID, seenTrace string
	h := start(t, nil, func(s *Server) {
		Unary(s.Service("demo.v1.Trace"), "Ping", Method[str, str]{Run: func(ctx context.Context, in str) (str, error) {
			seenRID, seenTrace = graft.RequestID(ctx), graft.TraceID(ctx)
			_, child := graft.StartSpan(ctx, graft.SpanClient, "inner work")
			child.End(nil)
			return in, nil
		}})
	})
	ctx, root := graft.StartSpan(graft.WithRequestID(context.Background(), "req-abc"), graft.SpanServer, "GET /outer")
	if _, err := Call[str, str](h.conn, "demo.v1.Trace", "Ping")(ctx, msg("x")); err != nil {
		t.Fatal(err)
	}
	root.End(nil)

	if seenRID != "req-abc" {
		t.Fatalf("the request id travels with the call: %q", seenRID)
	}
	client, ok1 := rec.Find("demo.v1.Trace/Ping")
	var server tracetest.Span
	var found bool
	for _, sp := range rec.Spans() {
		if sp.Name == "demo.v1.Trace/Ping" && sp.Kind == graft.SpanServer {
			server, found = sp, true
		}
	}
	if !ok1 || !found {
		t.Fatalf("a client span and a server span: %+v", rec.Spans())
	}
	rootSpan, _ := rec.Find("GET /outer")
	if client.Kind != graft.SpanClient && server.Kind != graft.SpanServer {
		t.Fatal("kinds")
	}
	if server.TraceID != rootSpan.TraceID || seenTrace != rootSpan.TraceID {
		t.Fatalf("one trace across the call: root %s server %s handler %s", rootSpan.TraceID, server.TraceID, seenTrace)
	}
	if server.ParentID == "" || server.Attrs["rpc.system"] != "grpc" || server.Attrs["rpc.service"] != "demo.v1.Trace" || server.Attrs["rpc.method"] != "Ping" || server.Attrs["rpc.grpc.status_code"] != 0 {
		t.Fatalf("%+v", server)
	}
	if inner, _ := rec.Find("inner work"); inner.ParentID != server.SpanID {
		t.Fatalf("work inside the handler is a child of the server span: %+v", inner)
	}
}

func TestMetrics(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		svc := greeter(s)
		Unary(svc, "Fail", Method[str, str]{Run: func(context.Context, str) (str, error) { return nil, ErrNoUser }})
	})
	for range 3 {
		_, _ = Call[str, str](h.conn, "demo.v1.Greeter", "Greet")(context.Background(), msg("x"))
	}
	_, _ = Call[str, str](h.conn, "demo.v1.Greeter", "Fail")(context.Background(), msg("x"))
	got := map[string]float64{}
	var hist graft.MetricSample
	for _, m := range h.srv.Metrics() {
		switch m.Name {
		case "rpc_server_handled_total":
			got[m.Labels["method"]+"/"+m.Labels["code"]] = m.Value
		case "rpc_server_handling_seconds":
			if m.Labels["method"] == "Greet" {
				hist = m
			}
		case "rpc_server_in_flight":
			if m.Value != 0 {
				t.Errorf("nothing in flight: %+v", m)
			}
		}
	}
	if got["Greet/OK"] != 3 || got["Fail/NotFound"] != 1 {
		t.Fatalf("%v", got)
	}
	if hist.Count != 3 || len(hist.BucketCounts) != len(hist.Buckets)+1 || hist.Sum <= 0 {
		t.Fatalf("%+v", hist)
	}
}

// ---- declarations

func TestBadDeclarationsPanicAtStartup(t *testing.T) {
	srv, err := NewServer(Config{Disabled: true, MaxRecvBytes: 1 << 20, MaxSendBytes: 1 << 20, KeepaliveTime: time.Minute, KeepaliveTimeout: time.Second,
		KeepaliveMinTime: time.Second, ShutdownTimeout: time.Second, Health: true}, quiet, nil, graft.Info{})
	if err != nil {
		t.Fatal(err)
	}
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected a panic", name)
			}
		}()
		f()
	}
	mustPanic("unqualified service", func() { srv.Service("Greeter") })
	mustPanic("slash in service", func() { srv.Service("a.b/C") })
	svc := srv.Service("demo.v1.Ok")
	mustPanic("nil Run", func() { Unary(svc, "M", Method[str, str]{}) })
	Unary(svc, "M", Method[str, str]{Run: func(context.Context, str) (str, error) { return nil, nil }})
	mustPanic("duplicate method", func() {
		Unary(svc, "M", Method[str, str]{Run: func(context.Context, str) (str, error) { return nil, nil }})
	})
	mustPanic("bad method name", func() {
		Unary(svc, "a/b", Method[str, str]{Run: func(context.Context, str) (str, error) { return nil, nil }})
	})
	if srv.Service("demo.v1.Ok") != svc {
		t.Fatal("the same service name returns the same service")
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop(context.Background())
	mustPanic("declaring after start", func() { srv.Service("demo.v1.Late") })
	mustPanic("method after start", func() {
		Unary(svc, "Late", Method[str, str]{Run: func(context.Context, str) (str, error) { return nil, nil }})
	})
}

// A service from generated stubs is just a grpc.ServiceDesc.
type echoImpl struct{}

var echoDesc = grpc.ServiceDesc{
	ServiceName: "demo.v1.Echo", HandlerType: (*any)(nil),
	Methods: []grpc.MethodDesc{{MethodName: "Say", Handler: func(_ any, ctx context.Context, dec func(any) error, ic grpc.UnaryServerInterceptor) (any, error) {
		in := new(wrapperspb.StringValue)
		if err := dec(in); err != nil {
			return nil, err
		}
		call := func(ctx context.Context, req any) (any, error) {
			if id, ok := graft.IdentityFrom(ctx); ok {
				return msg("echo to " + id.Subject), nil
			}
			return msg("echo " + req.(*wrapperspb.StringValue).Value), nil
		}
		return ic(ctx, in, &grpc.UnaryServerInfo{FullMethod: "/demo.v1.Echo/Say"}, call)
	}}},
}

func TestServicesFromGeneratedStubsGetTheSameBehaviour(t *testing.T) {
	g := &fakeGuard{}
	h := start(t, nil, func(s *Server) {
		s.SetGuard(g)
		s.RegisterGenerated(&echoDesc, echoImpl{}, Access{Auth: Authenticated()})
	})
	say := Call[str, str](h.conn, "demo.v1.Echo", "Say")
	if _, err := say(context.Background(), msg("x")); errs.From(err).GRPCCode != int(codes.Unauthenticated) {
		t.Fatalf("the service-level Auth applies to every method: %v", err)
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer good")
	var hdr metadata.MD
	res, err := say(ctx, msg("x"), grpc.Header(&hdr))
	if err != nil || res.Value != "echo to ada" || len(hdr.Get(requestIDKey)) == 0 {
		t.Fatalf("%v %v %v", res, err, hdr)
	}
}

// ---- health

func Health(conn grpc.ClientConnInterface, service string) (string, error) {
	out := new(healthpb.HealthCheckResponse)
	if err := conn.Invoke(context.Background(), "/grpc.health.v1.Health/Check", &healthpb.HealthCheckRequest{Service: service}, out); err != nil {
		return "", err
	}
	return out.GetStatus().String(), nil
}

type failing struct{ err atomic.Pointer[error] }

func (f *failing) HealthName() string { return "dep" }
func (f *failing) HealthCheck(context.Context) error {
	if e := f.err.Load(); e != nil {
		return *e
	}
	return nil
}

func TestHealthFollowsReadiness(t *testing.T) {
	dep := &failing{}
	h := start(t, nil, func(s *Server) { greeter(s) }, graft.NewModule("dep", graft.Provide(func() *failing { return dep })))
	if st, err := Health(h.conn, ""); err != nil || st != "SERVING" {
		t.Fatalf("%q %v", st, err)
	}
	if st, err := Health(h.conn, "demo.v1.Greeter"); err != nil || st != "SERVING" {
		t.Fatalf("a registered service is known: %q %v", st, err)
	}
	if _, err := Health(h.conn, "no.such.Service"); status.Code(err) != codes.NotFound {
		t.Fatalf("%v", err)
	}
	boom := errors.New("db down")
	dep.err.Store(&boom)
	time.Sleep(1100 * time.Millisecond) // results are cached for a second, so probes cannot hammer dependencies
	if st, _ := Health(h.conn, ""); st != "NOT_SERVING" {
		t.Fatalf("a failing health check makes the service NOT_SERVING: %q", st)
	}
}

func TestStopMakesHealthNotServingAndDrainsCalls(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	h := start(t, nil, func(s *Server) {
		Unary(s.Service("demo.v1.Drain"), "Slow", Method[str, str]{Run: func(ctx context.Context, in str) (str, error) {
			close(started)
			<-release
			return msg("finished"), nil
		}})
	})
	res := make(chan string, 1)
	go func() {
		r, err := Call[str, str](h.conn, "demo.v1.Drain", "Slow")(context.Background(), msg("x"))
		if err != nil {
			res <- err.Error()
			return
		}
		res <- r.Value
	}()
	<-started
	stopped := make(chan error, 1)
	go func() { stopped <- h.srv.Stop(context.Background()) }()
	time.Sleep(100 * time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("Stop must wait for the in-flight call")
	default:
	}
	close(release)
	if got := <-res; got != "finished" {
		t.Fatalf("a graceful stop lets in-flight calls complete: %q", got)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestShutdownTimeoutForcesStop(t *testing.T) {
	started := make(chan struct{})
	h := start(t, map[string]any{"grpc": map[string]any{"disabled": true, "shutdown_timeout": "100ms"}}, func(s *Server) {
		Unary(s.Service("demo.v1.Stuck"), "Hang", Method[str, str]{Run: func(ctx context.Context, in str) (str, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}})
	})
	go Call[str, str](h.conn, "demo.v1.Stuck", "Hang")(context.Background(), msg("x"))
	<-started
	begin := time.Now()
	err := h.srv.Stop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not finish") || time.Since(begin) > 3*time.Second {
		t.Fatalf("%v after %v", err, time.Since(begin))
	}
}

// ---- real network, TLS config, client behaviour

func TestRealListenerAndConfigValidation(t *testing.T) {
	h := start(t, map[string]any{"grpc": map[string]any{"port": 0}}, func(s *Server) { greeter(s) })
	if h.srv.Addr() == "" {
		t.Fatal("a listening address")
	}
	conn, err := Dial(h.srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if r, err := Call[str, str](conn, "demo.v1.Greeter", "Greet")(context.Background(), msg("tcp")); err != nil || r.Value != "hello tcp" {
		t.Fatalf("%v %v", r, err)
	}
	for _, bad := range []Config{{TLSCert: "a.crt"}, {TLSKey: "a.key"}, {TLSClientCA: "ca.crt"}, {TLSCert: "/nope.crt", TLSKey: "/nope.key"}} {
		bad.MaxRecvBytes, bad.MaxSendBytes = 1<<20, 1<<20
		if _, err := NewServer(bad, quiet, nil, graft.Info{}); err == nil {
			t.Errorf("%+v must be rejected", bad)
		}
	}
	_, err = graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{"grpc": map[string]any{"reflection": "maybe"}})), Module())
	if err == nil || !strings.Contains(err.Error(), "grpc.reflection") {
		t.Fatalf("%v", err)
	}
}

func TestClientRetriesOnlyIdempotentCallsAndOnlyTransientFailures(t *testing.T) {
	var attempts atomic.Int32
	h := start(t, nil, func(s *Server) {
		svc := s.Service("demo.v1.Flaky")
		Unary(svc, "Read", Method[str, str]{Run: func(context.Context, str) (str, error) {
			if attempts.Add(1) <= 2 {
				return nil, errs.Unavailable("BUSY", "later")
			}
			return msg("ok"), nil
		}})
		Unary(svc, "Missing", Method[str, str]{Run: func(context.Context, str) (str, error) {
			attempts.Add(1)
			return nil, ErrNoUser
		}})
	})
	fast := WithRetry(resilience.RetryConfig{MaxRetries: 2, Backoff: resilience.BackoffConfig{Base: time.Millisecond, Max: 2 * time.Millisecond}})
	if r, err := Call[str, str](h.conn, "demo.v1.Flaky", "Read", fast)(context.Background(), msg("x")); err != nil || r.Value != "ok" || attempts.Load() != 3 {
		t.Fatalf("idempotent calls retry transient failures: %v %v attempts=%d", r, err, attempts.Load())
	}
	attempts.Store(0)
	if _, err := Call[str, str](h.conn, "demo.v1.Flaky", "Read")(context.Background(), msg("x")); errs.From(err).Code != "BUSY" || attempts.Load() != 1 {
		t.Fatalf("without Idempotent there is no retry: %v attempts=%d", err, attempts.Load())
	}
	attempts.Store(0)
	if _, err := Call[str, str](h.conn, "demo.v1.Flaky", "Missing", fast)(context.Background(), msg("x")); !errors.Is(err, ErrNoUser) || attempts.Load() != 1 {
		t.Fatalf("a NotFound is not retried: %v attempts=%d", err, attempts.Load())
	}
	_ = Idempotent() // the default policy is built from the same option
}

func TestClientDefaultTimeoutAndBreaker(t *testing.T) {
	// nothing listens here: connections are refused
	br := resilience.NewBreaker(resilience.BreakerConfig{Name: "dead", Failures: 2, Cooldown: time.Hour})
	conn, err := Dial("127.0.0.1:1", WithBreaker(br), WithDefaultTimeout(300*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call := Call[str, str](conn, "demo.v1.Greeter", "Greet")
	for range 2 {
		if _, err := call(context.Background(), msg("x")); status.Code(errors.Unwrap(err)) != codes.Unavailable && status.Code(errors.Unwrap(err)) != codes.DeadlineExceeded {
			t.Fatalf("%v", err)
		}
	}
	if br.State() != resilience.Open {
		t.Fatalf("repeated failures open the breaker: %s", br.State())
	}
	begin := time.Now()
	_, err = call(context.Background(), msg("x"))
	if e := errs.From(err); e.GRPCCode != int(codes.Unavailable) || time.Since(begin) > 50*time.Millisecond {
		t.Fatalf("an open breaker fails at once: %v after %v", err, time.Since(begin))
	}
}

var _ = sync.Mutex{}

func configOf(m map[string]any) *config.Config { return config.FromMap(m) }

func TestTenantMetadataIsForwardedOnlyWhenAskedFor(t *testing.T) {
	h := start(t, nil, func(s *Server) {
		Unary(s.Service("demo.v1.Who"), "Tenant", Method[str, str]{Run: func(ctx context.Context, _ str) (str, error) {
			md, _ := metadata.FromIncomingContext(ctx)
			return msg(strings.Join(md.Get("x-tenant"), ",")), nil
		}})
	})
	ctx := graft.WithTenant(context.Background(), "acme")
	call := func(conn *grpc.ClientConn) string {
		t.Helper()
		r, err := Call[str, str](conn, "demo.v1.Who", "Tenant")(ctx, msg("x"))
		if err != nil {
			t.Fatal(err)
		}
		return r.Value
	}
	if v := call(h.conn); v != "" {
		t.Fatalf("a tenant id is information, not sent unless asked: %q", v)
	}
	fwd, err := h.srv.Conn(WithTenantMetadata("X-Tenant"))
	if err != nil {
		t.Fatal(err)
	}
	if v := call(fwd); v != "acme" {
		t.Fatalf("%q", v)
	}
	if r, _ := Call[str, str](fwd, "demo.v1.Who", "Tenant")(context.Background(), msg("x")); r.Value != "" {
		t.Fatal("no tenant in the context, nothing to forward")
	}
}

func TestOversizedMetadataIsRefused(t *testing.T) {
	h := start(t, map[string]any{"grpc": map[string]any{"disabled": true, "max_header_bytes": 4096}}, func(s *Server) { greeter(s) })
	greet := Call[str, str](h.conn, "demo.v1.Greeter", "Greet")
	if r, err := greet(context.Background(), msg("ok")); err != nil || r.Value != "hello ok" {
		t.Fatalf("normal calls are unaffected: %v %v", r, err)
	}
	big := metadata.AppendToOutgoingContext(context.Background(), "x-padding", strings.Repeat("a", 64<<10))
	if _, err := greet(big, msg("x")); err == nil {
		t.Fatal("64 KiB of metadata must be refused when the limit is 4 KiB")
	}
	if r, err := greet(context.Background(), msg("still fine")); err != nil || r.Value != "hello still fine" {
		t.Fatalf("the connection and server survive: %v %v", r, err)
	}
}
