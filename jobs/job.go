// Package jobs adds durable background jobs and a scheduler to a Graft
// application, on top of the db module. Jobs are rows in your own database:
// enqueueing joins the current transaction, so "save the order and send the
// confirmation" either both happen or neither does.
//
//	var SendWelcome = jobs.Define[WelcomeEmail]("email.welcome", jobs.DefaultMaxAttempts(8))
//
//	// anywhere, usually inside a db.Tx:
//	SendWelcome.Enqueue(ctx, q, WelcomeEmail{UserID: 42})
//
//	// in a module:
//	SendWelcome.Handle(worker, func(ctx context.Context, m WelcomeEmail) error { ... })
//
// Delivery is at-least-once: a job may run again after a crash or a lost
// lease, so handlers must be idempotent.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Job is a typed job definition: a name bound to a payload type, declared
// once and used for both enqueueing and handling.
type Job[T any] struct {
	name string
	def  defaults
}

type defaults struct {
	queue       string
	maxAttempts int
	priority    int
}

// Define declares a job. Names are stable identifiers stored with each queued
// job, so renaming one orphans jobs already queued under the old name.
func Define[T any](name string, opts ...DefineOption) Job[T] {
	if name == "" {
		panic("jobs: a job needs a name")
	}
	d := defaults{queue: "default"}
	for _, o := range opts {
		o(&d)
	}
	declareJob[T](name, d)
	return Job[T]{name: name, def: d}
}

// Name returns the job name.
func (j Job[T]) Name() string { return j.name }

// DefineOption sets definition-level defaults.
type DefineOption func(*defaults)

// DefaultQueue sets the queue jobs are enqueued to (default "default").
func DefaultQueue(q string) DefineOption { return func(d *defaults) { d.queue = q } }

// DefaultMaxAttempts sets how many tries a job gets by default.
func DefaultMaxAttempts(n int) DefineOption { return func(d *defaults) { d.maxAttempts = n } }

// DefaultPriority sets the priority jobs are enqueued with (default 0; see
// Priority).
func DefaultPriority(n int) DefineOption { return func(d *defaults) { d.priority = n } }

// EnqueueOption customises one Enqueue.
type EnqueueOption func(*enqueueOpts)

type enqueueOpts struct {
	queue       string
	maxAttempts int
	runAt       time.Time
	delay       time.Duration
	unique      string
	priority    int
	batchID     string // set internally for batch callbacks
	batchPos    int
}

// OnQueue overrides the queue for this job.
func OnQueue(q string) EnqueueOption { return func(o *enqueueOpts) { o.queue = q } }

// Priority sets this job's priority: among the jobs that are due on a queue,
// workers claim higher priorities first (then the earliest due). The default
// is 0, or the job's DefaultPriority; negative values run after it. A
// priority orders the backlog; it does not pre-empt jobs already running.
func Priority(n int) EnqueueOption { return func(o *enqueueOpts) { o.priority = n } }

// MaxAttempts overrides the number of tries for this job.
func MaxAttempts(n int) EnqueueOption { return func(o *enqueueOpts) { o.maxAttempts = n } }

// Delay makes the job available after d.
func Delay(d time.Duration) EnqueueOption { return func(o *enqueueOpts) { o.delay = d } }

// RunAt makes the job available at t.
func RunAt(t time.Time) EnqueueOption { return func(o *enqueueOpts) { o.runAt = t } }

// Unique deduplicates by key: while a job with this key is pending or running,
// enqueueing another returns ErrDuplicate. Once it finishes the key is free
// again.
func Unique(key string) EnqueueOption { return func(o *enqueueOpts) { o.unique = key } }

// ErrDuplicate is returned by Enqueue when a Unique key is already queued.
// It is usually safe to ignore.
var ErrDuplicate = errors.New("jobs: a job with this unique key is already queued")

// Enqueue stores the job. If ctx carries a db transaction (db.Tx) the job is
// part of it: it becomes visible only when the transaction commits and vanishes
// if it rolls back. It returns the job id.
func (j Job[T]) Enqueue(ctx context.Context, q *Queue, payload T, opts ...EnqueueOption) (string, error) {
	o := enqueueOpts{queue: j.def.queue, maxAttempts: j.def.maxAttempts, priority: j.def.priority}
	for _, opt := range opts {
		opt(&o)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("jobs: encoding %s payload: %w", j.name, err)
	}
	return q.enqueue(ctx, j.name, b, o)
}

// HandleOption customises a handler.
type HandleOption func(*handler)

// Timeout bounds each run; exceeding it fails that attempt.
func Timeout(d time.Duration) HandleOption { return func(h *handler) { h.timeout = d } }

// Backoff sets the delay before retry number attempt (1 = after the first
// failure). The default is exponential from 5s, capped at 1h, with jitter.
func Backoff(f func(attempt int) time.Duration) HandleOption {
	return func(h *handler) { h.backoff = f }
}

type handler struct {
	name    string
	run     func(ctx context.Context, payload []byte) error
	timeout time.Duration
	backoff func(attempt int) time.Duration
}

// Handle registers the function that runs this job on w. It panics if the job
// already has a handler (registration happens at startup).
func (j Job[T]) Handle(w *Worker, fn func(ctx context.Context, payload T) error, opts ...HandleOption) {
	h := &handler{name: j.name, timeout: 5 * time.Minute, backoff: defaultBackoff,
		run: func(ctx context.Context, raw []byte) error {
			var p T
			if err := json.Unmarshal(raw, &p); err != nil {
				return Permanent(fmt.Errorf("decoding payload: %w", err)) // retrying cannot fix a bad payload
			}
			return fn(ctx, p)
		}}
	for _, o := range opts {
		o(h)
	}
	w.register(h)
}

// Permanent wraps an error so the job is not retried: it goes straight to the
// dead state. Use it for failures retrying cannot fix (invalid input).
func Permanent(err error) error { return permanentError{err} }

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}
