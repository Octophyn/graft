package rpc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

func sortedStrings(s []string) []string { sort.Strings(s); return s }

const requestIDKey = "x-request-id"

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// splitMethod turns "/pkg.Service/Method" into its parts.
func splitMethod(full string) (service, method string) {
	full = strings.TrimPrefix(full, "/")
	service, method, _ = strings.Cut(full, "/")
	return service, method
}

func quietMethod(full string) bool {
	return strings.HasPrefix(full, "/grpc.health.v1.") || strings.HasPrefix(full, "/grpc.reflection.")
}

// begin sets up the request context (request id, trace continuation) and
// returns it with a function that finishes the call: it converts the error to a
// status, records metrics, writes the access log and ends the span.
func (s *Server) begin(ctx context.Context, full string) (context.Context, func(error) error) {
	start := time.Now()
	md, _ := metadata.FromIncomingContext(ctx)
	rid := first(md, requestIDKey)
	if rid == "" || len(rid) > 128 {
		rid = newRequestID()
	}
	ctx = graft.WithRequestID(ctx, rid)
	_ = grpc.SetHeader(ctx, metadata.Pairs(requestIDKey, rid))

	var span graft.Span = noSpan{}
	if graft.TracingEnabled() {
		carrier := map[string]string{}
		for _, k := range []string{"traceparent", "tracestate", "baggage"} {
			if v := first(md, k); v != "" {
				carrier[k] = v
			}
		}
		ctx = graft.ExtractContext(ctx, carrier)
		svc, method := splitMethod(full)
		ctx, span = graft.StartSpan(ctx, graft.SpanServer, svc+"/"+method,
			graft.StringAttr("rpc.system", "grpc"), graft.StringAttr("rpc.service", svc), graft.StringAttr("rpc.method", method))
	}
	svc, method := splitMethod(full)
	s.metrics.started(svc, method)

	return ctx, func(err error) error {
		out, internal := toStatus(err, s.info.Name)
		code := status.Code(out)
		d := time.Since(start)
		s.metrics.finished(svc, method, code, d)
		if internal {
			s.log.ErrorContext(ctx, "rpc failed", "method", full, "code", code.String(), "error", err)
		}
		if s.cfg.AccessLog {
			lvl := slog.LevelInfo
			if quietMethod(full) {
				lvl = slog.LevelDebug
			} else if internal {
				lvl = slog.LevelError
			}
			attrs := []slog.Attr{slog.String("method", full), slog.String("code", code.String()), slog.Duration("duration", d)}
			if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
				attrs = append(attrs, slog.String("peer", p.Addr.String()))
			}
			s.log.LogAttrs(ctx, lvl, "rpc", attrs...)
		}
		span.SetAttrs(graft.IntAttr("rpc.grpc.status_code", int(code)))
		var spanErr error
		switch code {
		case codes.Unknown, codes.Internal, codes.DataLoss, codes.Unavailable, codes.DeadlineExceeded:
			spanErr = fmt.Errorf("grpc %s", code)
		}
		span.End(spanErr)
		return out
	}
}

type noSpan struct{}

func (noSpan) SetName(string)         {}
func (noSpan) SetAttrs(...graft.Attr) {}
func (noSpan) End(error)              {}

func first(md metadata.MD, key string) string {
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}

// access authenticates the call through the guard, if any, by presenting the
// call to it as the request it understands: the metadata become headers, so
// the security module's JWT, API-key and scope handling applies unchanged.
func (s *Server) access(ctx context.Context, full string) (context.Context, error) {
	g := s.loadGuard()
	if g == nil {
		return ctx, nil
	}
	mi := s.methods[full]
	if mi == nil {
		// Only the built-in health and reflection services are served without
		// a declaration; anything else reaching here was registered some other
		// way, and must not run unauthenticated because of it.
		if quietMethod(full) {
			return ctx, nil
		}
		return ctx, status.Error(codes.PermissionDenied, "method has no access declaration")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	h := make(http.Header, len(md))
	for k, vs := range md {
		if strings.HasPrefix(k, ":") {
			continue
		}
		h[http.CanonicalHeaderKey(k)] = append([]string(nil), vs...)
	}
	remote := ""
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		remote = p.Addr.String()
	}
	req := (&http.Request{Method: http.MethodPost, URL: &url.URL{Path: full}, Header: h, Host: first(md, ":authority"),
		RemoteAddr: remote, Proto: "HTTP/2.0", ProtoMajor: 2}).WithContext(ctx)
	out, err := g.Authorize(req, web.Access{Endpoint: mi.label(), Auth: mi.auth, Public: mi.public, Tenant: mi.tenant})
	if err != nil {
		return ctx, err
	}
	return out.Context(), nil
}

func (s *Server) timeout(ctx context.Context, full string) (context.Context, context.CancelFunc) {
	if mi := s.methods[full]; mi != nil && mi.timeout > 0 {
		return context.WithTimeout(ctx, mi.timeout)
	}
	return ctx, func() {}
}

func (s *Server) recovered(ctx context.Context, full string, p any) error {
	s.log.ErrorContext(ctx, "panic in rpc handler", "method", full, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
	return status.Error(codes.Internal, "internal error")
}

func (s *Server) unaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (resp any, err error) {
	ctx, finish := s.begin(ctx, info.FullMethod)
	defer func() {
		if p := recover(); p != nil {
			err = s.recovered(ctx, info.FullMethod, p)
		}
		err = finish(err)
	}()
	if ctx, err = s.access(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	ctx, cancel := s.timeout(ctx, info.FullMethod)
	defer cancel()
	return h(ctx, req)
}

type ctxStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (c *ctxStream) Context() context.Context { return c.ctx }

func (s *Server) streamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) (err error) {
	ctx, finish := s.begin(ss.Context(), info.FullMethod)
	defer func() {
		if p := recover(); p != nil {
			err = s.recovered(ctx, info.FullMethod, p)
		}
		err = finish(err)
	}()
	if ctx, err = s.access(ctx, info.FullMethod); err != nil {
		return err
	}
	ctx, cancel := s.timeout(ctx, info.FullMethod)
	defer cancel()
	return h(srv, &ctxStream{ServerStream: ss, ctx: ctx})
}
