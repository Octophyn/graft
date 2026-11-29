// Package tracetest provides a Tracer that records spans in memory, for testing
// code that is instrumented with graft.StartSpan: assert on span names, kinds,
// attributes, errors and, through propagation, on which trace they belong to.
//
//	rec := tracetest.Install(t)
//	... exercise the code ...
//	span := rec.Find("SELECT")
package tracetest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Octophyn/graft"
)

// Span is a recorded span.
type Span struct {
	Name     string
	Kind     graft.SpanKind
	Attrs    map[string]any
	TraceID  string
	SpanID   string
	ParentID string
	Err      error
	Ended    bool
}

// Recorder is a graft.Tracer that keeps every span.
type Recorder struct {
	mu    sync.Mutex
	spans []*Span
	seq   atomic.Int64
}

// New returns a recorder (not yet installed).
func New() *Recorder { return &Recorder{} }

// Install installs a recorder as the process tracer for the duration of the test.
func Install(t testing.TB) *Recorder {
	t.Helper()
	r := New()
	graft.SetTracer(r)
	t.Cleanup(func() { graft.SetTracer(nil) })
	return r
}

type ctxKey struct{}

type active struct{ traceID, spanID string }

// Start implements graft.Tracer.
func (r *Recorder) Start(ctx context.Context, kind graft.SpanKind, name string, attrs ...graft.Attr) (context.Context, graft.Span) {
	s := &Span{Name: name, Kind: kind, Attrs: map[string]any{}, SpanID: fmt.Sprintf("span-%d", r.seq.Add(1))}
	if parent, ok := ctx.Value(ctxKey{}).(active); ok {
		s.TraceID, s.ParentID = parent.traceID, parent.spanID
	} else {
		s.TraceID = fmt.Sprintf("trace-%d", r.seq.Add(1))
	}
	for _, a := range attrs {
		s.Attrs[a.Key] = a.Value
	}
	r.mu.Lock()
	r.spans = append(r.spans, s)
	r.mu.Unlock()
	ctx = context.WithValue(ctx, ctxKey{}, active{s.TraceID, s.SpanID})
	ctx = graft.WithSpanID(graft.WithTraceID(ctx, s.TraceID), s.SpanID)
	return ctx, &handle{r: r, s: s}
}

type handle struct {
	r *Recorder
	s *Span
}

func (h *handle) SetName(n string) { h.r.mu.Lock(); h.s.Name = n; h.r.mu.Unlock() }
func (h *handle) SetAttrs(attrs ...graft.Attr) {
	h.r.mu.Lock()
	for _, a := range attrs {
		h.s.Attrs[a.Key] = a.Value
	}
	h.r.mu.Unlock()
}
func (h *handle) End(err error) { h.r.mu.Lock(); h.s.Err, h.s.Ended = err, true; h.r.mu.Unlock() }

// Inject implements graft.Tracer: the carrier holds a fake "traceparent".
func (r *Recorder) Inject(ctx context.Context) map[string]string {
	if a, ok := ctx.Value(ctxKey{}).(active); ok {
		return map[string]string{"traceparent": a.traceID + "/" + a.spanID}
	}
	return nil
}

// Extract implements graft.Tracer.
func (r *Recorder) Extract(ctx context.Context, carrier map[string]string) context.Context {
	var traceID, spanID string
	if n, _ := fmt.Sscanf(carrier["traceparent"], "%s", &traceID); n == 0 {
		return ctx
	}
	for i := 0; i < len(traceID); i++ {
		if traceID[i] == '/' {
			traceID, spanID = traceID[:i], traceID[i+1:]
			break
		}
	}
	return context.WithValue(ctx, ctxKey{}, active{traceID, spanID})
}

// Spans returns a copy of every recorded span, oldest first.
func (r *Recorder) Spans() []Span {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Span, len(r.spans))
	for i, s := range r.spans {
		c := *s
		c.Attrs = map[string]any{}
		for k, v := range s.Attrs {
			c.Attrs[k] = v
		}
		out[i] = c
	}
	return out
}

// Find returns the first span with the name, and whether it exists.
func (r *Recorder) Find(name string) (Span, bool) {
	for _, s := range r.Spans() {
		if s.Name == name {
			return s, true
		}
	}
	return Span{}, false
}

// Named returns every span with the name.
func (r *Recorder) Named(name string) []Span {
	var out []Span
	for _, s := range r.Spans() {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}
