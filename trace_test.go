package graft_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/tracetest"
)

func TestNoTracerIsANoOp(t *testing.T) {
	graft.SetTracer(nil)
	if graft.TracingEnabled() {
		t.Fatal("no tracer installed")
	}
	ctx, span := graft.StartSpan(context.Background(), graft.SpanServer, "x", graft.StringAttr("a", "b"))
	span.SetName("y")
	span.SetAttrs(graft.IntAttr("n", 1))
	span.End(nil)
	if graft.InjectContext(ctx) != nil {
		t.Fatal("nothing to propagate without a tracer")
	}
	if graft.ExtractContext(ctx, map[string]string{"traceparent": "x"}) != ctx {
		t.Fatal("without a tracer, extraction returns the context untouched")
	}
	if n := testing.AllocsPerRun(100, func() { _, s := graft.StartSpan(ctx, graft.SpanClient, "q"); s.End(nil) }); n > 0 {
		t.Fatalf("an uninstrumented StartSpan must not allocate, got %v", n)
	}
	// Attributes too: the caller's variadic slice must not escape.
	if n := testing.AllocsPerRun(100, func() {
		_, s := graft.StartSpan(ctx, graft.SpanClient, "q", graft.StringAttr("db.system", "postgresql"), graft.IntAttr("n", 1))
		s.End(nil)
	}); n > 0 {
		t.Fatalf("an uninstrumented StartSpan with attributes must not allocate, got %v", n)
	}
}

func TestInstalledTracerReceivesSpansAndPropagates(t *testing.T) {
	rec := tracetest.Install(t)
	ctx, root := graft.StartSpan(context.Background(), graft.SpanServer, "GET /x", graft.StringAttr("http.route", "/x"))
	cctx, child := graft.StartSpan(ctx, graft.SpanClient, "SELECT")
	child.End(nil)
	root.SetName("GET /renamed")
	root.End(nil)

	spans := rec.Spans()
	if len(spans) != 2 || spans[1].ParentID != spans[0].SpanID || spans[1].TraceID != spans[0].TraceID {
		t.Fatalf("a child shares its parent's trace: %+v", spans)
	}
	if spans[0].Name != "GET /renamed" || spans[0].Attrs["http.route"] != "/x" || !spans[0].Ended {
		t.Fatalf("%+v", spans[0])
	}
	carrier := graft.InjectContext(cctx)
	if carrier == nil {
		t.Fatal("inject")
	}
	// another process continues the trace from the carrier
	remote := graft.ExtractContext(context.Background(), carrier)
	_, continued := graft.StartSpan(remote, graft.SpanConsumer, "process")
	continued.End(nil)
	if got := rec.Spans()[2]; got.TraceID != spans[0].TraceID {
		t.Fatalf("extract must continue the same trace: %+v", got)
	}
}

func TestLogsCarryTraceAndSpanIDs(t *testing.T) {
	rec := tracetest.Install(t)
	var buf bytes.Buffer
	log := graft.NewLogger(&buf, "prod", nil)
	ctx, span := graft.StartSpan(context.Background(), graft.SpanServer, "req")
	log.InfoContext(ctx, "hello")
	span.End(nil)
	s := rec.Spans()[0]
	out := buf.String()
	if !strings.Contains(out, `"trace_id":"`+s.TraceID+`"`) || !strings.Contains(out, `"span_id":"`+s.SpanID+`"`) {
		t.Fatalf("log lines inside a span must carry its ids so logs and traces correlate: %s", out)
	}
}

func TestUntracedSuppressesSpansForBackgroundWork(t *testing.T) {
	rec := tracetest.Install(t)
	bg := graft.Untraced(context.Background())
	ctx, s := graft.StartSpan(bg, graft.SpanClient, "poll")
	_, child := graft.StartSpan(ctx, graft.SpanClient, "claim")
	child.End(nil)
	s.End(nil)
	if len(rec.Spans()) != 0 {
		t.Fatalf("a poller must not create a trace per cycle: %+v", rec.Spans())
	}
	// a real request is unaffected, and anything it starts is traced
	_, real := graft.StartSpan(context.Background(), graft.SpanServer, "req")
	real.End(nil)
	if len(rec.Spans()) != 1 {
		t.Fatal("tracing otherwise works as before")
	}
}

func TestSpanObserversSeeSpansWithOrWithoutATracer(t *testing.T) {
	graft.SetTracer(nil)
	var mu sync.Mutex
	var got []graft.SpanRecord
	stop := graft.ObserveSpans(func(r graft.SpanRecord) { mu.Lock(); got = append(got, r); mu.Unlock() })
	if !graft.TracingEnabled() {
		t.Fatal("an observer makes instrumentation record attributes")
	}
	ctx := graft.WithRequestID(context.Background(), "req-1")
	_, s := graft.StartSpan(ctx, graft.SpanClient, "SELECT", graft.StringAttr("db.query.text", "SELECT 1"))
	s.SetAttrs(graft.IntAttr("rows", 3))
	s.SetName("SELECT users")
	time.Sleep(2 * time.Millisecond)
	s.End(errors.New("boom"))
	// work that opted out is invisible, as it is to tracers
	_, hidden := graft.StartSpan(graft.Untraced(ctx), graft.SpanClient, "poll")
	hidden.End(nil)

	if len(got) != 1 {
		t.Fatalf("one span: %+v", got)
	}
	r := got[0]
	if r.Name != "SELECT users" || r.Kind != graft.SpanClient || r.RequestID != "req-1" || r.Attrs["db.query.text"] != "SELECT 1" ||
		r.Attrs["rows"] != 3 || r.Err == nil || r.Duration < time.Millisecond {
		t.Fatalf("%+v", r)
	}

	// With a tracer too, both see the span, and the observer learns the trace id.
	rec := tracetest.Install(t)
	_, s2 := graft.StartSpan(ctx, graft.SpanServer, "GET /x")
	s2.End(nil)
	if len(got) != 2 || got[1].TraceID == "" || got[1].TraceID != rec.Spans()[0].TraceID {
		t.Fatalf("%+v", got)
	}

	stop()
	stop() // idempotent
	graft.SetTracer(nil)
	if graft.TracingEnabled() {
		t.Fatal("nothing observes any more")
	}
	if n := testing.AllocsPerRun(100, func() { _, s := graft.StartSpan(ctx, graft.SpanClient, "q"); s.End(nil) }); n > 0 {
		t.Fatalf("back to a free no-op, got %v allocs", n)
	}
}

func TestSpanObserversCanBeRemovedIndependently(t *testing.T) {
	var a, b atomic.Int32
	stopA := graft.ObserveSpans(func(graft.SpanRecord) { a.Add(1) })
	stopB := graft.ObserveSpans(func(graft.SpanRecord) { b.Add(1) })
	defer stopB()
	span := func() { _, s := graft.StartSpan(context.Background(), graft.SpanInternal, "x"); s.End(nil) }
	span()
	stopA()
	span()
	if a.Load() != 1 || b.Load() != 2 {
		t.Fatalf("a=%d b=%d", a.Load(), b.Load())
	}
}
