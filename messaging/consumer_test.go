package messaging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/tracetest"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type Order struct {
	ID    int    `json:"id"`
	Email string `json:"email"`
}

func testConsumers(t *testing.T, b Broker, mod func(*Config)) *Consumers {
	t.Helper()
	cfg := Config{Concurrency: 4, MaxAttempts: 3, BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond, Partitions: 4}
	if mod != nil {
		mod(&cfg)
	}
	return NewConsumers(b, cfg, quiet, NewMetrics())
}

func start(t *testing.T, c *Consumers) {
	t.Helper()
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.Stop(ctx)
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

var ctx = context.Background()

func TestTypedRoundTripWithEnvelopeAndContext(t *testing.T) {
	b := NewMemory(4)
	topic := NewTopic[Order]("orders.created", WithVersion[Order](3))
	c := testConsumers(t, b, nil)
	got := make(chan struct {
		v Order
		m Meta
		r string
		n string
	}, 1)
	Subscribe(c, topic, "billing", func(ctx context.Context, o Order) error {
		m, _ := MetaFrom(ctx)
		got <- struct {
			v Order
			m Meta
			r string
			n string
		}{o, m, graft.RequestID(ctx), graft.TenantFrom(ctx)}
		return nil
	})
	start(t, c)

	pctx := graft.WithTenant(graft.WithRequestID(ctx, "req-42"), "acme")
	if err := topic.Publish(pctx, b, Order{7, "ada@example.com"}, Key("order-7"), Header("source", "test")); err != nil {
		t.Fatal(err)
	}
	select {
	case g := <-got:
		if g.v != (Order{7, "ada@example.com"}) {
			t.Fatalf("%+v", g.v)
		}
		if g.r != "req-42" || g.n != "acme" {
			t.Fatalf("the publisher's request id and tenant must reach the handler: %q %q", g.r, g.n)
		}
		h := g.m.Headers
		if h[HeaderID] == "" || g.m.ID != h[HeaderID] || h[HeaderVersion] != "3" || h[HeaderContentType] != "application/json" ||
			h[HeaderPublishedAt] == "" || !strings.Contains(h[HeaderType], "Order") || h["source"] != "test" {
			t.Fatalf("envelope headers: %v", h)
		}
		if g.m.Topic != "orders.created" || g.m.Group != "billing" || g.m.Key != "order-7" || g.m.Attempt != 1 || g.m.Delivery != 1 {
			t.Fatalf("%+v", g.m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no delivery")
	}
}

func TestEachPublishGetsAUniqueIDUnlessGiven(t *testing.T) {
	topic := NewTopic[Order]("t")
	m1, _ := topic.Message(ctx, Order{})
	m2, _ := topic.Message(ctx, Order{})
	m3, _ := topic.Message(ctx, Order{}, WithID("fixed"))
	if m1.Headers[HeaderID] == m2.Headers[HeaderID] || m3.Headers[HeaderID] != "fixed" {
		t.Fatal("ids: unique by default, settable for the outbox")
	}
}

func TestRetryThenSucceed(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	c := testConsumers(t, b, nil)
	var attempts atomic.Int32
	var metaAttempts []int
	var mu sync.Mutex
	Subscribe(c, topic, "g", func(ctx context.Context, o Order) error {
		m, _ := MetaFrom(ctx)
		mu.Lock()
		metaAttempts = append(metaAttempts, m.Attempt)
		mu.Unlock()
		if attempts.Add(1) < 3 {
			return errors.New("downstream unavailable")
		}
		return nil
	})
	start(t, c)
	_ = topic.Publish(ctx, b, Order{ID: 1})
	eventually(t, "success on the third attempt", func() bool { return attempts.Load() == 3 && b.Pending("orders", "g") == 0 })
	mu.Lock()
	defer mu.Unlock()
	if len(metaAttempts) != 3 || metaAttempts[2] != 3 {
		t.Fatalf("the handler sees its attempt number: %v", metaAttempts)
	}
}

type dlqProbe struct {
	mu   sync.Mutex
	msgs []Message
}

func probeDLQ(t *testing.T, b Broker, dlq string) *dlqProbe {
	p := &dlqProbe{}
	_, err := b.Subscribe(ctx, SubscribeSpec{Topic: dlq, Group: "probe", MaxInFlight: 4}, func(_ context.Context, d Delivery) {
		p.mu.Lock()
		p.msgs = append(p.msgs, d.Message)
		p.mu.Unlock()
		_ = d.Ack()
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *dlqProbe) count() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.msgs) }

func TestExhaustedMessageGoesToTheDeadLetterTopic(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	dlq := probeDLQ(t, b, topic.DLQ())
	c := testConsumers(t, b, nil)
	var calls atomic.Int32
	Subscribe(c, topic, "billing", func(context.Context, Order) error { calls.Add(1); return errors.New("always fails") })
	start(t, c)
	_ = topic.Publish(ctx, b, Order{ID: 9}, Key("k"))
	eventually(t, "the dead-lettered message", func() bool { return dlq.count() == 1 })
	if calls.Load() != 3 {
		t.Fatalf("MaxAttempts=3 means three tries, got %d", calls.Load())
	}
	m := dlq.msgs[0]
	if m.Topic != "orders.dlq" || m.Key != "k" || !strings.Contains(string(m.Body), `"id":9`) {
		t.Fatalf("the original message is preserved: %+v", m)
	}
	if !strings.Contains(m.Headers[HeaderError], "always fails") || m.Headers[HeaderAttempts] != "3" ||
		m.Headers[HeaderSourceTopic] != "orders" || m.Headers[HeaderGroup] != "billing" || m.Headers[HeaderID] == "" {
		t.Fatalf("the failure is recorded in headers: %v", m.Headers)
	}
	eventually(t, "the original to be acknowledged", func() bool { return b.Pending("orders", "billing") == 0 })
}

func TestPermanentErrorsAndPoisonPayloadsSkipRetries(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	dlq := probeDLQ(t, b, topic.DLQ())
	c := testConsumers(t, b, nil)
	var calls atomic.Int32
	Subscribe(c, topic, "g", func(_ context.Context, o Order) error {
		calls.Add(1)
		if o.ID == 1 {
			return Permanent(errors.New("invalid order"))
		}
		return nil
	})
	start(t, c)
	_ = topic.Publish(ctx, b, Order{ID: 1})
	// a payload that is not an Order at all (someone published garbage)
	_ = b.Publish(ctx, Message{Topic: "orders", Body: []byte("{not json")})
	_ = topic.Publish(ctx, b, Order{ID: 2})
	eventually(t, "two dead letters and one success", func() bool { return dlq.count() == 2 && b.Pending("orders", "g") == 0 })
	if calls.Load() != 2 {
		t.Fatalf("the handler runs once for the permanent failure and once for the good message; never for garbage: %d", calls.Load())
	}
	if !strings.Contains(dlq.msgs[1].Headers[HeaderError], "decoding payload") || dlq.msgs[0].Headers[HeaderAttempts] != "1" {
		t.Fatalf("%v %v", dlq.msgs[0].Headers, dlq.msgs[1].Headers)
	}
}

func TestPanicsAreFailuresNotCrashes(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	dlq := probeDLQ(t, b, topic.DLQ())
	c := testConsumers(t, b, func(cfg *Config) { cfg.MaxAttempts = 2 })
	Subscribe(c, topic, "g", func(context.Context, Order) error { panic("handler bug") })
	start(t, c)
	_ = topic.Publish(ctx, b, Order{})
	eventually(t, "dead letter after a panicking handler", func() bool { return dlq.count() == 1 })
	if !strings.Contains(dlq.msgs[0].Headers[HeaderError], "panicked") {
		t.Fatalf("%v", dlq.msgs[0].Headers)
	}
}

type failingDLQ struct {
	Broker
	fail atomic.Bool
}

func (f *failingDLQ) Publish(ctx context.Context, msgs ...Message) error {
	if f.fail.Load() {
		for _, m := range msgs {
			if strings.HasSuffix(m.Topic, ".dlq") {
				return errors.New("broker unavailable")
			}
		}
	}
	return f.Broker.Publish(ctx, msgs...)
}

func TestAMessageIsNeverLostWhenDeadLetteringFails(t *testing.T) {
	mem := NewMemory(1)
	b := &failingDLQ{Broker: mem}
	b.fail.Store(true)
	topic := NewTopic[Order]("orders")
	c := testConsumers(t, b, func(cfg *Config) { cfg.MaxAttempts = 1 })
	var calls atomic.Int32
	Subscribe(c, topic, "g", func(context.Context, Order) error { calls.Add(1); return errors.New("nope") })
	start(t, c)
	_ = topic.Publish(ctx, b, Order{ID: 1})
	eventually(t, "the handler to run", func() bool { return calls.Load() >= 1 })
	time.Sleep(300 * time.Millisecond) // redeliveries retry the dead-letter move
	if mem.Pending("orders", "g") != 1 {
		t.Fatal("the message must stay unacknowledged while the dead-letter move keeps failing")
	}
	if calls.Load() != 1 {
		t.Fatalf("an exhausted message is not handled again on redelivery, only dead-lettered: %d calls", calls.Load())
	}
	b.fail.Store(false) // broker recovers
	dlq := probeDLQ(t, mem, topic.DLQ())
	eventually(t, "the dead letter once the broker is back", func() bool { return dlq.count() == 1 && mem.Pending("orders", "g") == 0 })
}

func TestNoDeadLetterOptionDropsExhaustedMessages(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	dlq := probeDLQ(t, b, topic.DLQ())
	c := testConsumers(t, b, nil)
	Subscribe(c, topic, "g", func(context.Context, Order) error { return errors.New("x") }, MaxAttempts(1), NoDeadLetter())
	start(t, c)
	_ = topic.Publish(ctx, b, Order{})
	eventually(t, "the message to be acknowledged", func() bool { return b.Pending("orders", "g") == 0 })
	time.Sleep(50 * time.Millisecond)
	if dlq.count() != 0 {
		t.Fatal("NoDeadLetter drops the message")
	}
}

func TestAFailingMessageBlocksItsKeyButNotOthers(t *testing.T) {
	b := NewMemory(4)
	topic := NewTopic[Order]("orders")
	c := testConsumers(t, b, func(cfg *Config) { cfg.MaxAttempts = 4 })
	var mu sync.Mutex
	var order []string
	var failures atomic.Int32
	Subscribe(c, topic, "g", func(_ context.Context, o Order) error {
		if o.Email == "a1" && failures.Add(1) < 3 {
			return errors.New("transient")
		}
		mu.Lock()
		order = append(order, o.Email)
		mu.Unlock()
		return nil
	})
	start(t, c)
	for _, e := range []string{"a1", "a2", "a3"} {
		_ = topic.Publish(ctx, b, Order{Email: e}, Key("A"))
	}
	_ = topic.Publish(ctx, b, Order{Email: "b1"}, Key("B"))
	eventually(t, "all four", func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == 4 })
	mu.Lock()
	defer mu.Unlock()
	var a []string
	for _, e := range order {
		if strings.HasPrefix(e, "a") {
			a = append(a, e)
		}
	}
	if strings.Join(a, ",") != "a1,a2,a3" {
		t.Fatalf("a retrying message must not be overtaken by later messages of its key: %v", order)
	}
}

func TestGracefulDrainWaitsAndForcedDrainReleases(t *testing.T) {
	t.Run("graceful", func(t *testing.T) {
		b := NewMemory(1)
		topic := NewTopic[Order]("orders")
		c := testConsumers(t, b, nil)
		started := make(chan struct{})
		Subscribe(c, topic, "g", func(context.Context, Order) error { close(started); time.Sleep(150 * time.Millisecond); return nil })
		if err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		_ = topic.Publish(ctx, b, Order{})
		<-started
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := c.Stop(sctx); err != nil {
			t.Fatal(err)
		}
		if b.Pending("orders", "g") != 0 {
			t.Fatal("a handler running at shutdown finishes and its message is acknowledged")
		}
	})
	t.Run("forced", func(t *testing.T) {
		b := NewMemory(1)
		topic := NewTopic[Order]("orders")
		dlq := probeDLQ(t, b, topic.DLQ())
		c := testConsumers(t, b, nil)
		started := make(chan struct{})
		Subscribe(c, topic, "g", func(ctx context.Context, _ Order) error {
			close(started)
			<-ctx.Done() // a handler that honours cancellation
			return ctx.Err()
		})
		if err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		_ = topic.Publish(ctx, b, Order{})
		<-started
		sctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_ = c.Stop(sctx)
		if b.Pending("orders", "g") != 1 {
			t.Fatalf("an interrupted message must be redelivered, not lost: pending=%d", b.Pending("orders", "g"))
		}
		time.Sleep(50 * time.Millisecond)
		if dlq.count() != 0 {
			t.Fatal("being interrupted by shutdown is not a failure of the message: it must not be dead-lettered")
		}
		// the next instance picks it up, as a redelivery
		var delivery atomic.Int32
		c2 := testConsumers(t, b, nil)
		Subscribe(c2, topic, "g", func(ctx context.Context, _ Order) error {
			m, _ := MetaFrom(ctx)
			delivery.Store(int32(m.Delivery))
			return nil
		})
		start(t, c2)
		eventually(t, "redelivery to the next instance", func() bool { return delivery.Load() >= 2 })
	})
}

func TestConcurrencyOptionAllowsParallelHandlers(t *testing.T) {
	b := NewMemory(8)
	topic := NewTopic[Order]("orders")
	c := testConsumers(t, b, nil)
	var cur, peak atomic.Int32
	Subscribe(c, topic, "g", func(context.Context, Order) error {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		cur.Add(-1)
		return nil
	}, Concurrency(5))
	start(t, c)
	for i := range 40 {
		_ = topic.Publish(ctx, b, Order{ID: i}, Key(string(rune('a'+i%26))))
	}
	eventually(t, "drained", func() bool { return b.Pending("orders", "g") == 0 })
	if p := peak.Load(); p < 2 || p > 5 {
		t.Fatalf("expected parallel handling bounded by Concurrency(5), peak=%d", p)
	}
}

func TestDuplicateRegistrationPanics(t *testing.T) {
	c := testConsumers(t, NewMemory(1), nil)
	topic := NewTopic[Order]("orders")
	Subscribe(c, topic, "g", func(context.Context, Order) error { return nil })
	defer func() {
		if recover() == nil {
			t.Fatal("two handlers for one topic and group would split its messages unpredictably")
		}
	}()
	Subscribe(c, topic, "g", func(context.Context, Order) error { return nil })
}

func TestMetrics(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	c := testConsumers(t, b, nil)
	var n atomic.Int32
	Subscribe(c, topic, "g", func(context.Context, Order) error {
		if n.Add(1) == 1 {
			return errors.New("once")
		}
		return nil
	})
	c.m.lag = func() map[[2]string]int { return b.AllLag() }
	start(t, c)
	_ = topic.Publish(ctx, b, Order{})
	eventually(t, "processed", func() bool { return b.Pending("orders", "g") == 0 && n.Load() == 2 })
	got := map[string]float64{}
	for _, s := range c.m.Metrics() {
		key := s.Name
		if o := s.Labels["outcome"]; o != "" {
			key += "/" + o
		}
		got[key] = s.Value
	}
	if got["messaging_consumed_total/processed"] != 1 || got["messaging_consumed_total/retried"] != 1 || got["messaging_handler_seconds_count"] != 2 {
		t.Fatalf("%v", got)
	}
	if v, ok := got["messaging_consumer_lag"]; !ok || v != 0 {
		t.Fatalf("lag gauge: %v", got)
	}
}

func TestModuleEndToEnd(t *testing.T) {
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{"partitions": 2, "backoff_base": "1ms"}})
	topic := NewTopic[Order]("orders.created")
	got := make(chan Order, 1)
	var broker Broker
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), Module(),
		graft.NewModule("app", graft.Invoke(func(c *Consumers, b Broker) {
			broker = b
			Subscribe(c, topic, "search", func(_ context.Context, o Order) error { got <- o; return nil })
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := topic.Publish(ctx, broker, Order{ID: 5}); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-got:
		if o.ID != 5 {
			t.Fatalf("%+v", o)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the module's consumers must deliver")
	}
	var found bool
	for _, inst := range app.Container().Instances() {
		if hc, ok := inst.(graft.HealthChecker); ok && hc.HealthName() == "messaging" {
			found = hc.HealthCheck(ctx) == nil
		}
	}
	if !found {
		t.Fatal("the broker should be discoverable as a health check")
	}
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := app.Stop(sctx); err != nil {
		t.Fatal(err)
	}
	if err := broker.Publish(ctx, Message{Topic: "x"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("the application closes the broker on stop: %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{"concurrency": 0, "max_attempts": 0, "partitions": 0}})
	_, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), Module())
	for _, want := range []string{"messaging.concurrency", "messaging.max_attempts", "messaging.partitions"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %s in %v", want, err)
		}
	}
}

// ---- tracing

func TestConsumersContinueThePublishersTrace(t *testing.T) {
	rec := tracetest.Install(t)
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	c := testConsumers(t, b, nil)
	var attempts atomic.Int32
	var seenTrace atomic.Value
	Subscribe(c, topic, "billing", func(cx context.Context, _ Order) error {
		seenTrace.Store(graft.TraceID(cx))
		if attempts.Add(1) == 1 {
			return errors.New("transient")
		}
		return nil
	})
	start(t, c)

	rctx, request := graft.StartSpan(ctx, graft.SpanServer, "POST /orders")
	if err := topic.Publish(rctx, b, Order{ID: 1}); err != nil {
		t.Fatal(err)
	}
	request.End(nil)
	eventually(t, "processed", func() bool { return attempts.Load() == 2 && b.Pending("orders", "billing") == 0 })

	req, _ := rec.Find("POST /orders")
	pub, ok := rec.Find("publish orders")
	if !ok || pub.TraceID != req.TraceID || pub.ParentID != req.SpanID || pub.Kind != graft.SpanProducer {
		t.Fatalf("%+v", pub)
	}
	spans := rec.Named("process orders")
	if len(spans) != 2 {
		t.Fatalf("each handler attempt is a span: %+v", spans)
	}
	for _, s := range spans {
		if s.TraceID != req.TraceID || s.ParentID != pub.SpanID || s.Kind != graft.SpanConsumer || s.Attrs["messaging.consumer.group.name"] != "billing" {
			t.Fatalf("a consumer span is a child of the publish span, in the same trace: %+v", s)
		}
	}
	if spans[0].Err == nil || spans[1].Err != nil || spans[1].Attrs["messaging.message.attempt"] != 2 {
		t.Fatalf("%+v", spans)
	}
	if seenTrace.Load() != req.TraceID {
		t.Fatal("handlers log with the originating trace id")
	}
}

func TestDeadLettersKeepTheTraceContext(t *testing.T) {
	tracetest.Install(t)
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	dlq := probeDLQ(t, b, topic.DLQ())
	c := testConsumers(t, b, func(cfg *Config) { cfg.MaxAttempts = 1 })
	Subscribe(c, topic, "g", func(context.Context, Order) error { return errors.New("no") })
	start(t, c)
	rctx, sp := graft.StartSpan(ctx, graft.SpanServer, "req")
	_ = topic.Publish(rctx, b, Order{})
	sp.End(nil)
	eventually(t, "dead letter", func() bool { return dlq.count() == 1 })
	if dlq.msgs[0].Headers["traceparent"] == "" {
		t.Fatal("whoever investigates a dead letter can still jump to the trace that produced it")
	}
}

func TestBrokerChosenFromConfiguration(t *testing.T) {
	var built atomic.Bool
	var used Broker
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{"backoff_base": "1ms"}})
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg),
		Module(WithBrokerFunc(func(c *config.Config, _ *slog.Logger) (Broker, error) {
			built.Store(true)
			return NewMemory(2), nil // a driver would read c here
		})),
		graft.NewModule("t", graft.Invoke(func(b Broker) { used = b })))
	if err != nil {
		t.Fatal(err)
	}
	if !built.Load() || used == nil {
		t.Fatal("the driver factory must run, and its broker be the one injected")
	}
	_ = app

	_, err = graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg),
		Module(WithBrokerFunc(func(*config.Config, *slog.Logger) (Broker, error) { return nil, errors.New("brokers unreachable") })))
	if err == nil || !strings.Contains(err.Error(), "brokers unreachable") {
		t.Fatalf("a driver that cannot connect fails startup with its reason: %v", err)
	}
}

// A message the broker has delivered more than MaxAttempts times without an
// acknowledgement (its consumer kept dying mid-handling) is dead-lettered on
// arrival, not run again.
func TestARedeliveredTooOftenMessageIsDeadLetteredWithoutRunning(t *testing.T) {
	b := NewMemory(1)
	topic := NewTopic[Order]("orders")
	dlq := probeDLQ(t, b, topic.DLQ())
	c := testConsumers(t, b, nil)
	msg, err := topic.Message(ctx, Order{ID: 4})
	if err != nil {
		t.Fatal(err)
	}
	var acked, ran atomic.Bool
	d := NewDelivery(msg, 4, func() error { acked.Store(true); return nil }, func() error { return nil })
	c.process(ctx, d, "orders", "billing", subOptions{maxAttempts: 3, backoff: func(int) time.Duration { return 0 }}, topic.DLQ(),
		func(context.Context, []byte) error { ran.Store(true); return nil })
	if ran.Load() {
		t.Fatal("the handler must not run a fifth time")
	}
	eventually(t, "the dead-lettered message", func() bool { return dlq.count() == 1 })
	if !acked.Load() || !strings.Contains(dlq.msgs[0].Headers[HeaderError], "without being acknowledged") {
		t.Fatalf("acked=%v headers=%v", acked.Load(), dlq.msgs[0].Headers)
	}
}
