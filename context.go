package graft

import "context"

// The execution context is plain context.Context with typed accessors, so
// HTTP, gRPC, messages and jobs all carry the same information.

type ctxKey int

const (
	keyIdentity ctxKey = iota
	keyTenant
	keyRequestID
	keyTraceID
	keySpanID
)

// Identity is the authenticated principal.
type Identity struct {
	Subject string
	Roles   []string
	Scopes  []string
	Claims  map[string]any
	// Source names the authenticator that verified the caller ("jwt",
	// "apikey", ...). The security module sets it; it is empty for an
	// authenticator registered without a name.
	Source string
}

// HasRole reports whether the identity has the role.
func (i Identity) HasRole(role string) bool { return contains(i.Roles, role) }

// HasScope reports whether the identity has the scope.
func (i Identity) HasScope(scope string) bool { return contains(i.Scopes, scope) }

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// WithIdentity returns a context carrying the authenticated caller.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, keyIdentity, id)
}

// IdentityFrom returns the authenticated caller in ctx, if there is one.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(keyIdentity).(Identity)
	return id, ok
}

// WithTenant returns a context acting for a tenant.
func WithTenant(ctx context.Context, tenant string) context.Context {
	return context.WithValue(ctx, keyTenant, tenant)
}

// TenantFrom returns the tenant in ctx, or "" when there is none.
func TenantFrom(ctx context.Context) string { s, _ := ctx.Value(keyTenant).(string); return s }

// WithRequestID returns a context carrying a request id.
func WithRequestID(ctx context.Context, id string) context.Context {
	return &requestIDCtx{Context: ctx, id: id}
}

// requestIDCtx carries the request id. It is context.WithValue's job done in
// one allocation instead of two (the node and the boxed string): Value hands
// out a pointer to the id, which fits an interface without allocating. Every
// request sets one, so the saving is per request.
type requestIDCtx struct {
	context.Context
	id string
}

func (c *requestIDCtx) Value(key any) any {
	if key == keyRequestID {
		return &c.id
	}
	return c.Context.Value(key)
}

// RequestID returns the request id in ctx, or "".
func RequestID(ctx context.Context) string {
	if p, ok := ctx.Value(keyRequestID).(*string); ok {
		return *p
	}
	return ""
}

// WithTraceID returns a context carrying a trace id (tracer implementations call it).
func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, keyTraceID, id)
}

// TraceID returns the trace id in ctx, or "".
func TraceID(ctx context.Context) string { s, _ := ctx.Value(keyTraceID).(string); return s }

// WithSpanID returns a context carrying a span id (tracer implementations call it).
func WithSpanID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, keySpanID, id)
}

// SpanID returns the span id in ctx, or "".
func SpanID(ctx context.Context) string { s, _ := ctx.Value(keySpanID).(string); return s }
