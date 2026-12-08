// Package events is an in-process, typed event bus: one part of an
// application announces that something happened, other parts react, and
// neither imports the other.
//
//	type OrderPlaced struct{ OrderID int64 }
//
//	events.Subscribe(bus, func(ctx context.Context, e OrderPlaced) error {
//	    return mailer.Confirm(ctx, e.OrderID)
//	}, events.AfterCommit(), events.Async())
//
//	events.Publish(ctx, bus, OrderPlaced{OrderID: o.ID})
//
// A subscriber of type T receives events of type T; a subscriber of an
// interface type receives every event that implements it. Subscribers run
// synchronously in the publisher's goroutine, in the order they subscribed,
// and Publish returns their errors; Async subscribers run on a bounded worker
// pool instead, and their errors are logged. AfterCommit delays delivery until
// the database transaction in the publisher's context commits, and drops it if
// it rolls back (configure the module with WithAfterCommit(db.AfterCommit)).
//
// Events stay inside one process: for other services, or for delivery that
// must survive a crash, publish to a messaging topic through the outbox.
package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/Octophyn/graft"
)

// Config is the "events" configuration section.
type Config struct {
	// Workers run Async subscribers (default 4).
	Workers int `default:"4" validate:"min=1,max=1024"`
	// Queue bounds Async deliveries waiting for a worker (default 1024). When
	// it is full, Publish waits: backpressure instead of unbounded memory.
	Queue int `default:"1024" validate:"min=1,max=1000000"`
}

// Option configures the module.
type Option func(*options)

type options struct {
	afterCommit func(context.Context, func(context.Context))
}

// WithAfterCommit is how AfterCommit subscribers wait for a commit: pass
// db.AfterCommit (or your own function with its meaning: run fn once the
// transaction in ctx commits, never if it rolls back, now if there is none).
//
//	events.Module(events.WithAfterCommit(db.AfterCommit))
func WithAfterCommit(fn func(ctx context.Context, fn func(context.Context))) Option {
	return func(o *options) { o.afterCommit = fn }
}

// Module provides the *Bus (configured by the "events" section). Its async
// workers start and drain with the application.
func Module(opts ...Option) graft.Module {
	return graft.NewModule("events",
		graft.ProvideConfig[Config]("events"),
		graft.Provide(func(cfg Config, log *slog.Logger) *Bus {
			return New(cfg, log, opts...)
		}),
	)
}

// Bus delivers events to subscribers. It is safe for concurrent use.
type Bus struct {
	cfg         Config
	log         *slog.Logger
	afterCommit func(context.Context, func(context.Context))

	mu     sync.RWMutex
	subs   []*sub
	byType map[reflect.Type][]*sub // matching subscribers per event type, rebuilt after a change
	nextID uint64

	queue   chan job
	workers sync.WaitGroup
	pending pendingCount // queued or running async deliveries
	started atomic.Bool
	start   sync.Once
	stopMu  sync.RWMutex // orders admitting a delivery against Stop
	stopped bool
}

type sub struct {
	id          uint64
	name        string
	typ         reflect.Type
	accepts     func(any) bool
	call        func(context.Context, any) error
	async       bool
	afterCommit bool
}

type job struct {
	ctx context.Context
	s   *sub
	ev  any
}

// New returns a bus; Module is the usual way to get one.
func New(cfg Config, log *slog.Logger, opts ...Option) *Bus {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 4
	}
	if cfg.Queue <= 0 {
		cfg.Queue = 1024
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Bus{cfg: cfg, log: log.With("component", "events"), afterCommit: o.afterCommit,
		byType: map[reflect.Type][]*sub{}, queue: make(chan job, cfg.Queue)}
}

// SubscribeOption configures one subscription.
type SubscribeOption func(*sub)

// Async runs the subscriber on the bus's worker pool: Publish does not wait
// for it, and its error is logged rather than returned. Its context keeps the
// publisher's values (request id, trace, tenant) but not its cancellation.
func Async() SubscribeOption { return func(s *sub) { s.async = true } }

// AfterCommit delivers the event only once the database transaction in the
// publisher's context commits (immediately when there is none), and never if
// it rolls back: for side effects that must follow a durable write. The
// subscriber's error can then no longer fail the publish, so it is logged;
// combine with Async to keep it off the committing goroutine. The bus needs
// WithAfterCommit.
func AfterCommit() SubscribeOption { return func(s *sub) { s.afterCommit = true } }

// Named names the subscriber in logs and traces (default: its event type).
func Named(name string) SubscribeOption { return func(s *sub) { s.name = name } }

// Subscribe registers fn for events of type T (or implementing T, when T is an
// interface) and returns a function that removes it. It panics when
// AfterCommit is used on a bus without WithAfterCommit: that is a wiring
// mistake, found at startup.
func Subscribe[T any](b *Bus, fn func(ctx context.Context, event T) error, opts ...SubscribeOption) (unsubscribe func()) {
	if fn == nil {
		panic("events: Subscribe needs a function")
	}
	t := reflect.TypeFor[T]()
	s := &sub{
		name:    t.String(),
		typ:     t,
		accepts: func(ev any) bool { _, ok := ev.(T); return ok },
		call:    func(ctx context.Context, ev any) error { return fn(ctx, ev.(T)) },
	}
	for _, o := range opts {
		o(s)
	}
	if s.afterCommit && b.afterCommit == nil {
		panic(fmt.Sprintf("events: subscriber %s uses AfterCommit, but the bus has no WithAfterCommit (events.Module(events.WithAfterCommit(db.AfterCommit)))", s.name))
	}
	if s.async {
		b.start.Do(b.startWorkers)
	}
	b.mu.Lock()
	b.nextID++
	s.id = b.nextID
	b.subs = append(b.subs, s)
	clear(b.byType)
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i, x := range b.subs {
			if x == s {
				b.subs = append(b.subs[:i:i], b.subs[i+1:]...)
				clear(b.byType)
				return
			}
		}
	}
}

// matching returns the subscribers of ev's type, in subscription order.
func (b *Bus) matching(ev any) []*sub {
	t := reflect.TypeOf(ev)
	b.mu.RLock()
	subs, ok := b.byType[t]
	b.mu.RUnlock()
	if ok {
		return subs
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	subs = nil
	for _, s := range b.subs {
		if s.accepts(ev) {
			subs = append(subs, s)
		}
	}
	b.byType[t] = subs
	return subs
}

// ErrStopped is returned by Publish after the bus stopped, for events that
// have Async subscribers.
var ErrStopped = errors.New("events: the bus has stopped")

// Publish delivers ev to its subscribers. It runs the synchronous ones in
// order, waits for them, and returns their errors joined (every subscriber
// runs even if an earlier one failed); Async and AfterCommit deliveries are
// scheduled and do not affect the result. A panicking subscriber is reported
// as an error.
func Publish[T any](ctx context.Context, b *Bus, ev T) error {
	if any(ev) == nil {
		return errors.New("events: a nil event")
	}
	var errs []error
	for _, s := range b.matching(ev) {
		switch {
		case s.afterCommit:
			b.afterCommit(ctx, func(ctx context.Context) {
				if s.async {
					b.enqueue(ctx, s, ev)
					return
				}
				if err := b.run(ctx, s, ev); err != nil {
					b.log.Error("after-commit event subscriber failed", "subscriber", s.name, "error", err)
				}
			})
		case s.async:
			if err := b.enqueue(ctx, s, ev); err != nil {
				errs = append(errs, err)
			}
		default:
			if err := b.run(ctx, s, ev); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (b *Bus) run(ctx context.Context, s *sub, ev any) (err error) {
	ctx, span := graft.StartSpan(ctx, graft.SpanInternal, "event "+s.name, graft.StringAttr("event.type", reflect.TypeOf(ev).String()))
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("subscriber panicked: %v\n%s", p, debug.Stack())
		}
		span.End(err)
	}()
	return s.call(ctx, ev)
}

// enqueue hands an async delivery to the workers, waiting while the queue is
// full (backpressure) or until ctx is done.
func (b *Bus) enqueue(ctx context.Context, s *sub, ev any) error {
	b.stopMu.RLock()
	if b.stopped {
		b.stopMu.RUnlock()
		return ErrStopped
	}
	b.pending.add() // before Stop can start waiting: it counts this delivery
	b.stopMu.RUnlock()
	select {
	case b.queue <- job{ctx: context.WithoutCancel(ctx), s: s, ev: ev}:
		return nil
	case <-ctx.Done():
		b.pending.done()
		return fmt.Errorf("events: queueing %s: %w", s.name, ctx.Err())
	}
}

func (b *Bus) startWorkers() {
	b.started.Store(true)
	for range b.cfg.Workers {
		b.workers.Add(1)
		go func() {
			defer b.workers.Done()
			for j := range b.queue {
				if err := b.run(j.ctx, j.s, j.ev); err != nil {
					b.log.Error("async event subscriber failed", "subscriber", j.s.name, "error", err)
				}
				b.pending.done()
			}
		}()
	}
}

// Stop waits for queued and running async deliveries (until ctx is done),
// then stops the workers. Publish afterwards still runs synchronous
// subscribers; async ones are refused with ErrStopped.
func (b *Bus) Stop(ctx context.Context) error {
	b.stopMu.Lock()
	if b.stopped {
		b.stopMu.Unlock()
		return nil
	}
	b.stopped = true // no delivery is admitted from now on
	b.stopMu.Unlock()
	if err := b.Wait(ctx); err != nil {
		return fmt.Errorf("events: async subscribers did not finish before the deadline: %w", err)
	}
	if b.started.Load() {
		close(b.queue) // every admitted delivery was taken by a worker
		b.workers.Wait()
	}
	return nil
}

// Wait waits until no async delivery is queued or running, or ctx is done:
// in tests, after publishing, before checking what async subscribers did.
func (b *Bus) Wait(ctx context.Context) error {
	idle := b.pending.idle()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pendingCount counts deliveries in flight. Unlike a WaitGroup, it can be
// waited on while deliveries are being added.
type pendingCount struct {
	mu    sync.Mutex
	n     int
	ready chan struct{} // closed while n == 0
}

func (p *pendingCount) add() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == 0 || p.ready == nil {
		p.ready = make(chan struct{})
	}
	p.n++
}

func (p *pendingCount) done() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n--; p.n == 0 {
		close(p.ready)
	}
}

// idle returns a channel that is closed once nothing is pending.
func (p *pendingCount) idle() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == 0 {
		c := make(chan struct{})
		close(c)
		return c
	}
	return p.ready
}
