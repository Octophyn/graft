package graft

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Tracing in Graft is a small hook in the core: every module that does work
// worth tracing (HTTP, SQL, jobs, messaging) calls StartSpan, and a telemetry
// module installs the implementation (the otel module uses OpenTelemetry).
// With no tracer installed every call is a cheap no-op, so instrumentation
// costs nothing until you turn tracing on, and no module depends on a tracing
// library.

// SpanKind classifies a span.
type SpanKind int

// The kinds of span.
const (
	SpanInternal SpanKind = iota
	SpanServer            // handling an incoming request
	SpanClient            // calling something else (database, HTTP client)
	SpanProducer          // publishing a message or enqueueing a job
	SpanConsumer          // processing a message or a job
)

// Attr is a span attribute.
type Attr struct {
	Key   string
	Value any // string, int, int64, float64 or bool
}

// StringAttr builds a string span attribute.
func StringAttr(k, v string) Attr { return Attr{k, v} }

// IntAttr builds an int span attribute.
func IntAttr(k string, v int) Attr { return Attr{k, v} }

// Int64Attr builds an int64 span attribute.
func Int64Attr(k string, v int64) Attr { return Attr{k, v} }

// Float64Attr builds a float64 span attribute.
func Float64Attr(k string, v float64) Attr { return Attr{k, v} }

// BoolAttr builds a bool span attribute.
func BoolAttr(k string, v bool) Attr { return Attr{k, v} }

// Span is a running span.
type Span interface {
	// SetName renames the span: HTTP spans learn their route only after routing.
	SetName(name string)
	SetAttrs(attrs ...Attr)
	// End finishes the span; a non-nil err marks it failed.
	End(err error)
}

// Tracer is what a telemetry module installs.
type Tracer interface {
	// Start begins a span, a child of whatever span ctx carries, and returns a
	// context carrying the new span. The implementation also puts trace and
	// span ids in the context (WithTraceID, WithSpanID) so logs correlate.
	Start(ctx context.Context, kind SpanKind, name string, attrs ...Attr) (context.Context, Span)
	// Inject returns the propagation fields (for W3C Trace Context:
	// "traceparent", "tracestate") for the span in ctx, or nil. Store them with
	// anything that crosses an asynchronous boundary (a message, a job row).
	Inject(ctx context.Context) map[string]string
	// Extract returns a context continuing the trace described by carrier.
	Extract(ctx context.Context, carrier map[string]string) context.Context
}

type tracerBox struct{ t Tracer }

var activeTracer atomic.Pointer[tracerBox]

// SetTracer installs the process-wide tracer (nil removes it). The telemetry
// module calls it at startup.
func SetTracer(t Tracer) {
	if t == nil {
		activeTracer.Store(nil)
		return
	}
	activeTracer.Store(&tracerBox{t})
}

// TracingEnabled reports whether anything will record spans: a tracer or a span
// observer. Instrumentation uses it to skip building attributes when nothing
// will record them.
func TracingEnabled() bool { return activeTracer.Load() != nil || spanObservers.Load() != nil }

// SpanRecord describes a finished span, as seen by an observer.
type SpanRecord struct {
	Name      string
	Kind      SpanKind
	Start     time.Time
	Duration  time.Duration
	Attrs     map[string]any
	Err       error
	RequestID string // of the request the work belongs to, if any
	TraceID   string // empty when no tracer is installed
}

type observerList []*spanObserver

type spanObserver struct{ fn func(SpanRecord) }

var (
	spanObservers  atomic.Pointer[observerList]
	spanObserversM sync.Mutex
)

// ObserveSpans calls fn with every span that ends, whether or not a tracer is
// installed (an observer makes spans exist). It is how the dev tools show SQL
// queries and outbound calls with their timings. fn runs on the goroutine that
// ends the span and must be fast. The returned function removes the observer.
func ObserveSpans(fn func(SpanRecord)) (stop func()) {
	o := &spanObserver{fn}
	spanObserversM.Lock()
	defer spanObserversM.Unlock()
	var next observerList
	if cur := spanObservers.Load(); cur != nil {
		next = append(next, *cur...)
	}
	next = append(next, o)
	spanObservers.Store(&next)
	return func() {
		spanObserversM.Lock()
		defer spanObserversM.Unlock()
		cur := spanObservers.Load()
		if cur == nil {
			return
		}
		var rest observerList
		for _, x := range *cur {
			if x != o {
				rest = append(rest, x)
			}
		}
		if len(rest) == 0 {
			spanObservers.Store(nil)
			return
		}
		spanObservers.Store(&rest)
	}
}

// observedSpan reports to the observers when it ends, and passes everything
// through to the tracer's span, if there is one.
type observedSpan struct {
	inner Span
	obs   observerList

	mu        sync.Mutex
	name      string
	kind      SpanKind
	start     time.Time
	attrs     map[string]any
	requestID string
	traceID   string
}

func (s *observedSpan) SetName(name string) {
	s.inner.SetName(name)
	s.mu.Lock()
	s.name = name
	s.mu.Unlock()
}

func (s *observedSpan) SetAttrs(attrs ...Attr) {
	s.inner.SetAttrs(attrs...)
	s.mu.Lock()
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
	s.mu.Unlock()
}

func (s *observedSpan) End(err error) {
	s.inner.End(err)
	s.mu.Lock()
	rec := SpanRecord{Name: s.name, Kind: s.kind, Start: s.start, Duration: time.Since(s.start), Attrs: s.attrs,
		Err: err, RequestID: s.requestID, TraceID: s.traceID}
	s.mu.Unlock()
	for _, o := range s.obs {
		o.fn(rec)
	}
}

type noopSpan struct{}

func (noopSpan) SetName(string)   {}
func (noopSpan) SetAttrs(...Attr) {}
func (noopSpan) End(error)        {}

type untracedKey struct{}

// Untraced returns a context in which StartSpan does nothing, including for
// work started from it. Use it for background loops (pollers, lease renewals,
// startup DDL) that would otherwise create a trace of their own on every cycle.
func Untraced(ctx context.Context) context.Context {
	return context.WithValue(ctx, untracedKey{}, true)
}

// StartSpan starts a span with the installed tracer and reports it to any
// observers, or does nothing when there are neither.
func StartSpan(ctx context.Context, kind SpanKind, name string, attrs ...Attr) (context.Context, Span) {
	b, obs := activeTracer.Load(), spanObservers.Load()
	if (b == nil && obs == nil) || ctx.Value(untracedKey{}) != nil {
		return ctx, noopSpan{}
	}
	var inner Span = noopSpan{}
	if b != nil {
		// A copy: passing attrs itself to the interface method would make every
		// caller's attribute slice escape to the heap, traced or not.
		ctx, inner = b.t.Start(ctx, kind, name, append([]Attr(nil), attrs...)...)
	}
	if obs == nil {
		return ctx, inner
	}
	s := &observedSpan{inner: inner, obs: *obs, name: name, kind: kind, start: time.Now(),
		attrs: make(map[string]any, len(attrs)+2), requestID: RequestID(ctx), traceID: TraceID(ctx)}
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
	return ctx, s
}

// InjectContext returns the propagation fields for ctx's trace, or nil.
func InjectContext(ctx context.Context) map[string]string {
	if b := activeTracer.Load(); b != nil {
		return b.t.Inject(ctx)
	}
	return nil
}

// ExtractContext returns a context continuing the trace in carrier. With no
// tracer, or an empty carrier, it returns ctx unchanged.
func ExtractContext(ctx context.Context, carrier map[string]string) context.Context {
	if b := activeTracer.Load(); b != nil && len(carrier) > 0 {
		return b.t.Extract(ctx, carrier)
	}
	return ctx
}
