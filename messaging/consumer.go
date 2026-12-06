package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// Config is the "messaging" configuration section.
type Config struct {
	// Concurrency is the default number of messages a subscription processes at
	// once (it is also the in-flight limit that provides backpressure). Messages
	// of one partition are still processed in order.
	Concurrency int `default:"8" validate:"min=1,max=10000"`
	// MaxAttempts is the default number of handler tries before a message is
	// moved to the dead-letter topic.
	MaxAttempts int `config:"max_attempts" default:"5" validate:"min=1"`
	// BackoffBase and BackoffMax shape the wait between tries (exponential,
	// jittered). A failing message blocks its partition while it waits, which
	// preserves ordering.
	BackoffBase time.Duration `config:"backoff_base" default:"500ms" validate:"min=1ms"`
	BackoffMax  time.Duration `config:"backoff_max" default:"30s" validate:"min=1ms"`
	// HandlerTimeout bounds one handler call (0 = unbounded).
	HandlerTimeout time.Duration `config:"handler_timeout" default:"0s" validate:"min=0s"`
	// Partitions is the partition count of the built-in in-memory broker.
	Partitions int `default:"4" validate:"min=1,max=1024"`
	// Driver selects the default broker: "memory" (built in) or the name of a
	// registered driver such as "kafka" or "nats". Further brokers go under
	// messaging.brokers.<name>. Ignored when the module is given WithBroker or
	// WithBrokerFunc.
	Driver string `default:"memory"`
}

// SubscribeOption customises one subscription.
type SubscribeOption func(*subOptions)

type subOptions struct {
	concurrency int
	maxAttempts int
	backoff     func(attempt int) time.Duration
	timeout     time.Duration
	startAt     StartAt
	noDLQ       bool
}

// Concurrency overrides the in-flight limit for this subscription.
func Concurrency(n int) SubscribeOption { return func(o *subOptions) { o.concurrency = n } }

// MaxAttempts overrides the number of handler tries.
func MaxAttempts(n int) SubscribeOption { return func(o *subOptions) { o.maxAttempts = n } }

// Backoff sets the wait before retry number attempt (1 = after the first failure).
func Backoff(f func(attempt int) time.Duration) SubscribeOption {
	return func(o *subOptions) { o.backoff = f }
}

// Timeout bounds one handler call.
func Timeout(d time.Duration) SubscribeOption { return func(o *subOptions) { o.timeout = d } }

// From sets where a brand-new group starts (default Earliest).
func From(s StartAt) SubscribeOption { return func(o *subOptions) { o.startAt = s } }

// NoDeadLetter drops a message that exhausted its attempts instead of moving it
// to the dead-letter topic. Rarely what you want: the message is lost.
func NoDeadLetter() SubscribeOption { return func(o *subOptions) { o.noDLQ = true } }

// Permanent wraps an error so the message is not retried and goes straight to
// the dead-letter topic: use it when retrying cannot help (invalid payload).
func Permanent(err error) error { return permanentError{err} }

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Consumers runs the application's subscriptions: it subscribes at startup,
// retries failing handlers, moves exhausted messages to a dead-letter topic and
// drains in-flight handlers at shutdown.
type Consumers struct {
	broker Broker
	cfg    Config
	log    *slog.Logger
	m      *Metrics

	mu   sync.Mutex
	regs []*registration
	subs []Subscription

	ctx    context.Context // cancelled when shutdown outlasts the drain deadline
	cancel context.CancelFunc
}

type registration struct {
	topic, group string
	opts         subOptions
	spec         SubscribeSpec
	handle       func(ctx context.Context, d Delivery)
}

// NewConsumers builds the consumer runtime.
func NewConsumers(b Broker, cfg Config, log *slog.Logger, m *Metrics) *Consumers {
	ctx, cancel := context.WithCancel(context.Background())
	return &Consumers{broker: b, cfg: cfg, log: log.With("component", "messaging"), m: m, ctx: ctx, cancel: cancel}
}

// Subscribe registers a typed handler for topic in consumer group. Call it at
// startup (from graft.Invoke); the subscription starts with the application.
//
// The handler runs once per message. Return nil to acknowledge it. An error is
// retried with backoff up to the attempt limit, then the message is moved to the
// topic's dead-letter topic. Wrap an error with Permanent to skip the retries.
func Subscribe[T any](c *Consumers, t Topic[T], group string, h func(ctx context.Context, v T) error, opts ...SubscribeOption) {
	o := subOptions{concurrency: c.cfg.Concurrency, maxAttempts: c.cfg.MaxAttempts, timeout: c.cfg.HandlerTimeout,
		backoff: backoffFunc(c.cfg.BackoffBase, c.cfg.BackoffMax)}
	for _, opt := range opts {
		opt(&o)
	}
	r := &registration{topic: t.name, group: group, opts: o,
		spec: SubscribeSpec{Topic: t.name, Group: group, StartAt: o.startAt, MaxInFlight: o.concurrency}}
	r.handle = func(ctx context.Context, d Delivery) {
		c.process(ctx, d, t.name, group, o, t.DLQ(), func(ctx context.Context, body []byte) error {
			v, err := t.codec.Decode(body)
			if err != nil {
				return Permanent(fmt.Errorf("decoding payload: %w", err)) // retrying cannot fix a bad payload
			}
			return h(ctx, v)
		})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.regs {
		if x.topic == t.name && x.group == group {
			panic(fmt.Sprintf("messaging: group %q already subscribes to %q", group, t.name))
		}
	}
	c.regs = append(c.regs, r)
}

// Start subscribes every registration.
func (c *Consumers) Start(ctx context.Context) error {
	c.mu.Lock()
	regs := append([]*registration(nil), c.regs...)
	c.mu.Unlock()
	for _, r := range regs {
		sub, err := c.broker.Subscribe(ctx, r.spec, func(_ context.Context, d Delivery) { r.handle(c.ctx, d) })
		if err != nil {
			return fmt.Errorf("messaging: subscribing group %q to %q: %w", r.group, r.topic, err)
		}
		c.mu.Lock()
		c.subs = append(c.subs, sub)
		c.mu.Unlock()
		c.log.Info("consumer subscribed", "topic", r.topic, "group", r.group, "concurrency", r.spec.MaxInFlight)
	}
	return nil
}

// Stop drains: no new deliveries, running handlers get until ctx expires, then
// they are cancelled and their messages are handed back for redelivery.
func (c *Consumers) Stop(ctx context.Context) error {
	c.mu.Lock()
	subs := c.subs
	c.mu.Unlock()
	var errs []error
	var wg sync.WaitGroup
	for _, s := range subs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Close(ctx); err != nil {
				errs = append(errs, err)
			}
		}()
	}
	wait := make(chan struct{})
	go func() { wg.Wait(); close(wait) }()
	select {
	case <-wait:
	case <-ctx.Done():
		c.log.Warn("shutdown deadline reached with messages in flight; cancelling handlers")
		c.cancel()
		<-wait
	}
	c.cancel()
	return errors.Join(errs...)
}

// process handles one delivery: retries, dead-lettering, acknowledgement.
func (c *Consumers) process(ctx context.Context, d Delivery, topic, group string, o subOptions, dlq string, run func(context.Context, []byte) error) {
	msg := d.Message
	meta := Meta{ID: msg.Headers[HeaderID], Topic: topic, Group: group, Key: msg.Key, Partition: msg.Partition,
		Offset: msg.Offset, Headers: msg.Headers, Delivery: d.Attempt}
	if meta.ID == "" {
		meta.ID = fmt.Sprintf("%s/%d/%d", topic, msg.Partition, msg.Offset) // a message not published through a Topic
	}
	hctx := withMeta(ctx, meta)
	rid := msg.Headers[HeaderRequestID]
	if rid == "" {
		rid = "msg-" + shortID(meta.ID)
	}
	hctx = graft.WithRequestID(hctx, rid)
	if tn := msg.Headers[HeaderTenant]; tn != "" {
		hctx = graft.WithTenant(hctx, tn)
	}
	log := c.log.With("topic", topic, "group", group, "message_id", meta.ID, "request_id", rid)
	start := time.Now()

	// Continue the trace of the publisher (carried in the headers), then trace each attempt.
	hctx = graft.ExtractContext(hctx, traceHeaders(msg.Headers))

	// The attempts below restart with each delivery. A message the broker has
	// already delivered more than MaxAttempts times without an acknowledgement
	// either kept losing its consumer mid-handling (a crash, a kill, out of
	// memory), and running it again would take the next consumer down too, or
	// was exhausted and could not be dead-lettered: either way it goes straight
	// to the dead-letter topic (and stays unacknowledged if that fails again). (Brokers that
	// count deliveries, such as NATS, report it; Kafka counts only within one
	// process.)
	if d.Attempt > o.maxAttempts {
		cause := fmt.Errorf("delivered %d times without being acknowledged (its consumer stopped while handling it, or an earlier dead-letter move failed): not run again", d.Attempt)
		c.deadLetter(hctx, d, topic, group, dlq, o, d.Attempt, cause, log)
		c.m.record(topic, group, outcomeDead, time.Since(start))
		return
	}

	for attempt := 1; ; attempt++ {
		meta.Attempt = attempt
		actx, span := graft.StartSpan(withMeta(hctx, meta), graft.SpanConsumer, "process "+topic,
			graft.StringAttr("messaging.destination.name", topic), graft.StringAttr("messaging.consumer.group.name", group),
			graft.StringAttr("messaging.message.id", meta.ID), graft.IntAttr("messaging.message.attempt", attempt))
		err := c.call(actx, o.timeout, run, msg.Body)
		span.End(err)
		switch {
		case err == nil:
			if aerr := d.Ack(); aerr != nil {
				log.Error("acknowledging a message failed; it will be redelivered", "error", aerr)
			}
			c.m.record(topic, group, outcomeProcessed, time.Since(start))
			return
		case ctx.Err() != nil:
			// Shutdown interrupted us: this is not a failure of the message.
			_ = d.Nack()
			c.m.record(topic, group, outcomeReleased, time.Since(start))
			log.Info("message released for redelivery: shutting down")
			return
		case isPermanent(err) || attempt >= o.maxAttempts:
			c.deadLetter(hctx, d, topic, group, dlq, o, attempt, err, log)
			c.m.record(topic, group, outcomeDead, time.Since(start))
			return
		}
		wait := o.backoff(attempt)
		c.m.record(topic, group, outcomeRetried, time.Since(start))
		log.Warn("handler failed; retrying", "error", err, "attempt", attempt, "of", o.maxAttempts, "retry_in", wait.Round(time.Millisecond))
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			_ = d.Nack()
			return
		}
	}
}

func (c *Consumers) call(ctx context.Context, timeout time.Duration, run func(context.Context, []byte) error, body []byte) (err error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("handler panicked: %v\n%s", p, debug.Stack())
		}
	}()
	return run(ctx, body)
}

// deadLetter moves the message to the dead-letter topic with the failure
// recorded, then acknowledges it. If the move itself fails the message is
// nacked (redelivered), never dropped.
func (c *Consumers) deadLetter(ctx context.Context, d Delivery, topic, group, dlq string, o subOptions, attempts int, cause error, log *slog.Logger) {
	if o.noDLQ {
		log.Error("message dropped after exhausting its attempts (dead-lettering is disabled)", "error", cause)
		_ = d.Ack()
		return
	}
	dead := d.Message
	dead.Topic = dlq
	dead.Headers = copyHeaders(d.Message.Headers)
	if dead.Headers == nil {
		dead.Headers = map[string]string{}
	}
	text := cause.Error()
	if len(text) > 1000 {
		text = text[:1000] + "…"
	}
	dead.Headers[HeaderError], dead.Headers[HeaderAttempts] = text, strconv.Itoa(attempts)
	dead.Headers[HeaderSourceTopic], dead.Headers[HeaderGroup] = topic, group
	if err := c.broker.Publish(context.WithoutCancel(ctx), dead); err != nil {
		log.Error("could not dead-letter a message; it will be redelivered", "error", err, "handler_error", cause)
		_ = d.Nack()
		return
	}
	_ = d.Ack()
	log.Error("message moved to the dead-letter topic", "dlq", dlq, "attempts", attempts, "error", cause)
}

// traceHeaders picks the propagation headers out of a message's headers.
func traceHeaders(h map[string]string) map[string]string {
	if h["traceparent"] == "" {
		return nil
	}
	out := map[string]string{"traceparent": h["traceparent"]}
	if v := h["tracestate"]; v != "" {
		out["tracestate"] = v
	}
	if v := h["baggage"]; v != "" {
		out["baggage"] = v
	}
	return out
}

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

func backoffFunc(base, max time.Duration) func(int) time.Duration {
	return func(attempt int) time.Duration {
		d := time.Duration(float64(base) * math.Pow(2, float64(min(attempt-1, 30))))
		d = min(d, max)
		return d + time.Duration((rand.Float64()*0.4-0.2)*float64(d))
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ---- metrics

type outcome string

const (
	outcomeProcessed outcome = "processed"
	outcomeRetried   outcome = "retried"
	outcomeDead      outcome = "dead_lettered"
	outcomeReleased  outcome = "released"
)

// Metrics counts consumer outcomes per topic and group. The actuator discovers
// it automatically (graft.MetricsSource).
type Metrics struct {
	mu      sync.Mutex
	counts  map[[2]string]map[outcome]uint64
	seconds map[[2]string]float64
	runs    map[[2]string]uint64
	lag     func() map[[2]string]int
}

// NewMetrics builds the metrics collector.
func NewMetrics() *Metrics {
	return &Metrics{counts: map[[2]string]map[outcome]uint64{}, seconds: map[[2]string]float64{}, runs: map[[2]string]uint64{}}
}

func (m *Metrics) record(topic, group string, o outcome, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{topic, group}
	if m.counts[k] == nil {
		m.counts[k] = map[outcome]uint64{}
	}
	m.counts[k][o]++
	m.seconds[k] += d.Seconds()
	m.runs[k]++
}

// Metrics implements graft.MetricsSource.
func (m *Metrics) Metrics() []graft.MetricSample {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([][2]string, 0, len(m.counts))
	for k := range m.counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	var out []graft.MetricSample
	for _, k := range keys {
		for _, o := range []outcome{outcomeProcessed, outcomeRetried, outcomeDead, outcomeReleased} {
			out = append(out, graft.MetricSample{Name: "messaging_consumed_total", Help: "Messages handled, by outcome.", Kind: graft.Counter,
				Labels: map[string]string{"topic": k[0], "group": k[1], "outcome": string(o)}, Value: float64(m.counts[k][o])})
		}
		out = append(out,
			graft.MetricSample{Name: "messaging_handler_seconds_sum", Help: "Time spent in handlers.", Kind: graft.Counter,
				Labels: map[string]string{"topic": k[0], "group": k[1]}, Value: m.seconds[k]},
			graft.MetricSample{Name: "messaging_handler_seconds_count", Help: "Handler invocations.", Kind: graft.Counter,
				Labels: map[string]string{"topic": k[0], "group": k[1]}, Value: float64(m.runs[k])})
	}
	if m.lag != nil {
		for k, n := range m.lag() {
			out = append(out, graft.MetricSample{Name: "messaging_consumer_lag", Help: "Messages a group has not yet acknowledged.", Kind: graft.Gauge,
				Labels: map[string]string{"topic": k[0], "group": k[1]}, Value: float64(n)})
		}
	}
	return out
}
