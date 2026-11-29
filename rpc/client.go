package rpc

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/resilience"
)

type dialConfig struct {
	tenantKey string // metadata key to forward the tenant under; "" = do not forward
	creds     credentials.TransportCredentials
	timeout   time.Duration
	breaker   *resilience.Breaker
	extra     []grpc.DialOption
}

// DialOption customises Dial.
type DialOption func(*dialConfig)

// WithTLS connects with TLS (the default is a plaintext connection, fine inside
// a trusted network or for tests).
func WithTLS(c *tls.Config) DialOption {
	return func(d *dialConfig) { d.creds = credentials.NewTLS(c) }
}

// WithDefaultTimeout is the deadline given to calls that have none (default
// 10s; 0 leaves such calls unbounded).
func WithDefaultTimeout(t time.Duration) DialOption { return func(d *dialConfig) { d.timeout = t } }

// WithBreaker protects the connection with a circuit breaker: after repeated
// failures calls fail at once with an Unavailable status until a probe succeeds.
func WithBreaker(b *resilience.Breaker) DialOption { return func(d *dialConfig) { d.breaker = b } }

// WithTenantMetadata forwards the tenant of the calling context to the callee in
// the given metadata key (use the name the callee's tenancy module reads, "x-tenant"
// by default). It is opt-in because a tenant id is information: forward it only
// to services you run, never to third parties.
func WithTenantMetadata(key string) DialOption {
	return func(d *dialConfig) { d.tenantKey = strings.ToLower(key) }
}

// WithGRPCOptions passes options straight to grpc.NewClient.
func WithGRPCOptions(o ...grpc.DialOption) DialOption {
	return func(d *dialConfig) { d.extra = append(d.extra, o...) }
}

// Dial opens a client connection with Graft's client behaviour: the request id
// and trace context flow to the callee (so its spans join the caller's trace),
// each call is a client span, calls without a deadline get a default one, and an
// optional circuit breaker fails fast against a dead dependency. The connection
// connects lazily, as gRPC does.
func Dial(target string, opts ...DialOption) (*grpc.ClientConn, error) {
	cfg := &dialConfig{creds: insecure.NewCredentials(), timeout: 10 * time.Second}
	for _, o := range opts {
		o(cfg)
	}
	do := append([]grpc.DialOption{
		grpc.WithTransportCredentials(cfg.creds),
		grpc.WithChainUnaryInterceptor(cfg.unary),
		grpc.WithChainStreamInterceptor(cfg.stream),
	}, cfg.extra...)
	return grpc.NewClient(target, do...)
}

// outgoing adds the request id, trace context and (when configured) the tenant
// to the call's metadata.
func (c *dialConfig) outgoing(ctx context.Context) context.Context {
	var kv []string
	if rid := graft.RequestID(ctx); rid != "" {
		kv = append(kv, requestIDKey, rid)
	}
	if c.tenantKey != "" {
		if t := graft.TenantFrom(ctx); t != "" {
			kv = append(kv, c.tenantKey, t)
		}
	}
	for k, v := range graft.InjectContext(ctx) {
		kv = append(kv, k, v)
	}
	if len(kv) == 0 {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, kv...)
}

// breakerFailure says whether a status counts against the dependency's health:
// a caller's own mistakes (NotFound, InvalidArgument...) do not.
func breakerFailure(c codes.Code) bool {
	switch c {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Internal, codes.Unknown, codes.DataLoss, codes.ResourceExhausted:
		return true
	}
	return false
}

func (c *dialConfig) unary(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	var permit resilience.Permit
	if c.breaker != nil {
		p, ok := c.breaker.Allow()
		if !ok {
			return status.Error(codes.Unavailable, resilience.ErrCircuitOpen.Message)
		}
		permit = p
	}
	if _, has := ctx.Deadline(); !has && c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	svc, m := splitMethod(method)
	ctx, span := graft.StartSpan(ctx, graft.SpanClient, svc+"/"+m,
		graft.StringAttr("rpc.system", "grpc"), graft.StringAttr("rpc.service", svc), graft.StringAttr("rpc.method", m), graft.StringAttr("server.address", cc.Target()))
	err := invoker(c.outgoing(ctx), method, req, reply, cc, opts...)
	code := status.Code(err)
	span.SetAttrs(graft.IntAttr("rpc.grpc.status_code", int(code)))
	var spanErr error
	if err != nil && breakerFailure(code) {
		spanErr = err
	}
	span.End(spanErr)
	if c.breaker != nil {
		switch {
		case err == nil || !breakerFailure(code):
			permit.Record(true)
		case ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled):
			permit.Release() // the caller gave up: no verdict
		default:
			permit.Record(false)
		}
	}
	return err
}

func (c *dialConfig) stream(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	var permit resilience.Permit
	if c.breaker != nil {
		p, ok := c.breaker.Allow()
		if !ok {
			return nil, status.Error(codes.Unavailable, resilience.ErrCircuitOpen.Message)
		}
		permit = p
	}
	svc, m := splitMethod(method)
	ctx, span := graft.StartSpan(ctx, graft.SpanClient, svc+"/"+m,
		graft.StringAttr("rpc.system", "grpc"), graft.StringAttr("rpc.service", svc), graft.StringAttr("rpc.method", m), graft.StringAttr("server.address", cc.Target()))
	cs, err := streamer(c.outgoing(ctx), desc, cc, method, opts...)
	if err != nil {
		span.End(err)
		permit.Record(!breakerFailure(status.Code(err)))
		return nil, err
	}
	permit.Record(true) // the stream opened
	return &tracedStream{ClientStream: cs, span: span}, nil
}

// tracedStream ends the span when the stream does.
type tracedStream struct {
	grpc.ClientStream
	span graft.Span
	once sync.Once
}

func (t *tracedStream) RecvMsg(m any) error {
	err := t.ClientStream.RecvMsg(m)
	if err != nil {
		t.finish(err)
	}
	return err
}

func (t *tracedStream) finish(err error) {
	t.once.Do(func() {
		if errors.Is(err, io.EOF) {
			err = nil
		}
		t.span.End(err)
	})
}

// ---- typed calls

type clientConfig struct {
	retry *resilience.RetryConfig
}

// ClientOption customises Call.
type ClientOption func(*clientConfig)

// Idempotent marks the method safe to repeat, so transient failures
// (Unavailable, DeadlineExceeded, ResourceExhausted, Aborted) are retried twice
// with backoff. Do not use it for methods with side effects.
func Idempotent() ClientOption {
	return WithRetry(resilience.RetryConfig{MaxRetries: 2, Retryable: transient})
}

// WithRetry retries with a custom policy.
func WithRetry(cfg resilience.RetryConfig) ClientOption {
	return func(c *clientConfig) {
		if cfg.Retryable == nil {
			cfg.Retryable = transient
		}
		c.retry = &cfg
	}
}

func transient(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	return retryableCode(status.Code(err))
}

// Call returns a typed function that calls a unary method by service and method
// name. Failures come back as *errs.Error (see AsError), carrying the remote's
// stable code.
//
//	getUser := rpc.Call[*pb.GetUserRequest, *pb.User](conn, "users.v1.Users", "Get", rpc.Idempotent())
//	u, err := getUser(ctx, &pb.GetUserRequest{Id: 7})
//	if errors.Is(err, ErrUserNotFound) { ... }
func Call[Req, Res proto.Message](conn grpc.ClientConnInterface, service, method string, opts ...ClientOption) func(ctx context.Context, in Req, callOpts ...grpc.CallOption) (Res, error) {
	var cfg clientConfig
	for _, o := range opts {
		o(&cfg)
	}
	full := "/" + service + "/" + method
	invoke := func(ctx context.Context, in Req, callOpts []grpc.CallOption) (Res, error) {
		out := newMsg[Res]()
		if err := conn.Invoke(ctx, full, in, out, callOpts...); err != nil {
			var zero Res
			return zero, err
		}
		return out, nil
	}
	return func(ctx context.Context, in Req, callOpts ...grpc.CallOption) (Res, error) {
		var res Res
		var err error
		if cfg.retry != nil {
			res, err = resilience.Retry[Res](*cfg.retry).Execute(ctx, func(ctx context.Context) (Res, error) { return invoke(ctx, in, callOpts) })
		} else {
			res, err = invoke(ctx, in, callOpts)
		}
		if err != nil {
			var zero Res
			return zero, AsError(err)
		}
		return res, nil
	}
}

// Stream reads the messages of a server-streaming call.
type Stream[Res proto.Message] struct{ cs grpc.ClientStream }

// Recv returns the next message, or io.EOF when the stream ends normally.
// Other failures are *errs.Error values.
func (s *Stream[Res]) Recv() (Res, error) {
	out := newMsg[Res]()
	if err := s.cs.RecvMsg(out); err != nil {
		var zero Res
		if errors.Is(err, io.EOF) {
			return zero, io.EOF
		}
		return zero, AsError(err)
	}
	return out, nil
}

// CallServerStream returns a typed function that starts a server-streaming call.
// Cancel the context to stop the stream.
func CallServerStream[Req, Res proto.Message](conn grpc.ClientConnInterface, service, method string) func(ctx context.Context, in Req, callOpts ...grpc.CallOption) (*Stream[Res], error) {
	full := "/" + service + "/" + method
	desc := &grpc.StreamDesc{ServerStreams: true}
	return func(ctx context.Context, in Req, callOpts ...grpc.CallOption) (*Stream[Res], error) {
		cs, err := conn.NewStream(ctx, desc, full, callOpts...)
		if err != nil {
			return nil, AsError(err)
		}
		if err := cs.SendMsg(in); err != nil {
			return nil, AsError(err)
		}
		if err := cs.CloseSend(); err != nil {
			return nil, AsError(err)
		}
		return &Stream[Res]{cs: cs}, nil
	}
}
