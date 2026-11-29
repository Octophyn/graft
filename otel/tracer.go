package otel

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Octophyn/graft"
)

// tracer adapts an OpenTelemetry tracer and propagator to graft.Tracer.
type tracer struct {
	tr   trace.Tracer
	prop propagation.TextMapPropagator
}

func (t *tracer) Start(ctx context.Context, kind graft.SpanKind, name string, attrs ...graft.Attr) (context.Context, graft.Span) {
	opts := []trace.SpanStartOption{trace.WithSpanKind(spanKind(kind))}
	if len(attrs) > 0 {
		opts = append(opts, trace.WithAttributes(toAttributes(attrs)...))
	}
	ctx, sp := t.tr.Start(ctx, name, opts...)
	sc := sp.SpanContext()
	// Ids are put in the context even for spans that are not sampled, so logs
	// always carry a trace id and a downstream service can continue the trace.
	ctx = graft.WithSpanID(graft.WithTraceID(ctx, sc.TraceID().String()), sc.SpanID().String())
	return ctx, span{sp}
}

func (t *tracer) Inject(ctx context.Context) map[string]string {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return nil
	}
	carrier := propagation.MapCarrier{}
	t.prop.Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	return carrier
}

func (t *tracer) Extract(ctx context.Context, carrier map[string]string) context.Context {
	return t.prop.Extract(ctx, propagation.MapCarrier(carrier))
}

type span struct{ s trace.Span }

func (s span) SetName(n string)         { s.s.SetName(n) }
func (s span) SetAttrs(a ...graft.Attr) { s.s.SetAttributes(toAttributes(a)...) }
func (s span) End(err error) {
	if err != nil {
		s.s.RecordError(err)
		s.s.SetStatus(codes.Error, err.Error())
	}
	s.s.End()
}

func spanKind(k graft.SpanKind) trace.SpanKind {
	switch k {
	case graft.SpanServer:
		return trace.SpanKindServer
	case graft.SpanClient:
		return trace.SpanKindClient
	case graft.SpanProducer:
		return trace.SpanKindProducer
	case graft.SpanConsumer:
		return trace.SpanKindConsumer
	}
	return trace.SpanKindInternal
}

func toAttributes(in []graft.Attr) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(in))
	for _, a := range in {
		switch v := a.Value.(type) {
		case string:
			out = append(out, attribute.String(a.Key, v))
		case int:
			out = append(out, attribute.Int(a.Key, v))
		case int64:
			out = append(out, attribute.Int64(a.Key, v))
		case float64:
			out = append(out, attribute.Float64(a.Key, v))
		case bool:
			out = append(out, attribute.Bool(a.Key, v))
		}
	}
	return out
}
