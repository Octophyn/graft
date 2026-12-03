package graft

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
)

// AddLogHandler adds a destination for every log record of the application,
// next to its configured output: an exporter module (OpenTelemetry logs, a log
// shipper) calls it when it starts. The records arrive with the same
// request_id, trace_id, span_id, tenant and subject attributes the output
// gets, and through every logger derived from the application's (With,
// WithGroup), including loggers derived before h was added. h decides its own
// level (its Enabled method). The returned function removes h again; call it
// when the exporter stops.
//
// Experimental: new; it may change in a minor release until it has been used for a while.
func (a *App) AddLogHandler(h slog.Handler) (remove func()) {
	if h == nil {
		panic("graft: AddLogHandler needs a handler")
	}
	return a.sinks.add(contextHandler{h})
}

// logSinks are the handlers added with AddLogHandler. The list is replaced,
// never changed in place, so a record in flight sees a consistent one.
type logSinks struct {
	mu   sync.Mutex
	list atomic.Pointer[[]slog.Handler]
}

func (s *logSinks) add(h slog.Handler) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var next []slog.Handler
	if cur := s.list.Load(); cur != nil {
		next = append(next, *cur...)
	}
	next = append(next, h)
	s.list.Store(&next)
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			var kept []slog.Handler
			for _, x := range *s.list.Load() {
				if x != h {
					kept = append(kept, x)
				}
			}
			s.list.Store(&kept)
		})
	}
}

// fanoutHandler writes to the application's own handler and to every added
// sink. With no sink added it costs one atomic load per record. Attributes and
// groups added with With/WithGroup are replayed onto the sinks, so a sink
// added later still sees them; the derived sink handlers are cached per
// version of the list.
type fanoutHandler struct {
	primary slog.Handler
	sinks   *logSinks
	ops     []func(slog.Handler) slog.Handler
	cache   *atomic.Pointer[derivedSinks]
}

type derivedSinks struct {
	from *[]slog.Handler
	hs   []slog.Handler
}

func newFanout(primary slog.Handler, sinks *logSinks) *fanoutHandler {
	return &fanoutHandler{primary: primary, sinks: sinks, cache: new(atomic.Pointer[derivedSinks])}
}

func (f *fanoutHandler) current() []slog.Handler {
	list := f.sinks.list.Load()
	if list == nil || len(*list) == 0 {
		return nil
	}
	if d := f.cache.Load(); d != nil && d.from == list {
		return d.hs
	}
	hs := make([]slog.Handler, len(*list))
	for i, h := range *list {
		for _, op := range f.ops {
			h = op(h)
		}
		hs[i] = h
	}
	f.cache.Store(&derivedSinks{from: list, hs: hs})
	return hs
}

func (f *fanoutHandler) Enabled(ctx context.Context, l slog.Level) bool {
	if f.primary.Enabled(ctx, l) {
		return true
	}
	for _, h := range f.current() {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (f *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	var err error
	if f.primary.Enabled(ctx, r.Level) {
		err = f.primary.Handle(ctx, r)
	}
	for _, h := range f.current() {
		if h.Enabled(ctx, r.Level) {
			err = errors.Join(err, h.Handle(ctx, r.Clone())) // a sink may add attributes: give it its own record
		}
	}
	return err
}

func (f *fanoutHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return f.derive(f.primary.WithAttrs(as), func(h slog.Handler) slog.Handler { return h.WithAttrs(as) })
}

func (f *fanoutHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return f
	}
	return f.derive(f.primary.WithGroup(name), func(h slog.Handler) slog.Handler { return h.WithGroup(name) })
}

func (f *fanoutHandler) derive(primary slog.Handler, op func(slog.Handler) slog.Handler) *fanoutHandler {
	ops := append(append([]func(slog.Handler) slog.Handler(nil), f.ops...), op)
	return &fanoutHandler{primary: primary, sinks: f.sinks, ops: ops, cache: new(atomic.Pointer[derivedSinks])}
}
