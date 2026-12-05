// Package rabbitmq is a messaging.Broker on RabbitMQ (4.0 or later), over
// AMQP 0.9.1.
//
// A topic is a durable direct exchange. Each consumer group gets Partitions
// durable quorum queues bound to it, and a message is routed to one of them by
// a hash of its key (or round-robin without a key), so messages with the same
// key stay in order. Every queue has a single active consumer at a time: each
// member of a group consumes every partition with a random priority, and
// RabbitMQ makes the highest-priority consumer of each queue the active one, so
// a group's partitions spread over its members and move to another member when
// one leaves. Within a member a partition is processed one message at a time.
//
// Messages are persistent and published with publisher confirms: Publish
// returns once the broker has stored them. Deliveries are acknowledged
// explicitly; quorum queues count deliveries, so Delivery.Attempt grows across
// redeliveries, including after a consumer crashed.
//
// Unlike a log (Kafka, NATS JetStream), a queue only holds messages for groups
// that exist: messages published before a group first subscribes are not
// delivered to it, whatever SubscribeSpec.StartAt says, and a topic nobody
// subscribes to drops its messages. Dead-letter topics ("<topic>.dlq") are the
// exception: their queue is declared when the first dead letter is published,
// so dead letters are kept until they are replayed.
//
// The connection is re-established after a failure (with backoff), and
// subscriptions resume on the new connection.
package rabbitmq

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/Octophyn/graft/messaging"
)

// Options configures the broker.
type Options struct {
	// URL is the server, "amqp://host:5672/vhost" or "amqps://..." (TLS).
	// Credentials may be in it, or in Username and Password. Required.
	URL      string
	Username string
	Password string
	// TLS is the TLS configuration for an amqps:// URL (default: system roots).
	TLS *tls.Config
	// Partitions per topic and group (default 4). It bounds how many messages
	// of one group are processed in parallel, and must not change for a topic
	// once its queues exist (it decides which queue a key maps to).
	Partitions int
	// ExchangePrefix namespaces Graft's exchanges and queues (default "graft.").
	ExchangePrefix string
	// Heartbeat is how often the connection is checked (default 10s).
	Heartbeat time.Duration
	// ConnectionName identifies the connection in the management UI (default "graft").
	ConnectionName string
	// Logger receives connection events (default: discard).
	Logger *slog.Logger

	creds        *liveCreds // a password that follows secret rotation (OptionsFromSection)
	stopRotation func()
}

// dlqGroup is the one group of a dead-letter topic: every subscriber of a
// "<topic>.dlq" shares its queues, which exist from the first dead letter on.
const dlqGroup = "graft-dlq"

// keyHeader carries Message.Key; "x-" headers are the broker's and are not
// handed to the application.
const keyHeader = "x-graft-key"

// Broker implements messaging.Broker over RabbitMQ.
type Broker struct {
	o   Options
	log *slog.Logger

	mu     sync.Mutex
	conn   *amqp.Connection
	gen    chan struct{} // closed when the connection is replaced
	closed bool
	done   chan struct{}

	pubMu sync.Mutex
	pubCh *amqp.Channel

	declared sync.Map // topology already declared on this connection: key -> struct{}
	rr       atomic.Uint64
}

// New connects to RabbitMQ and returns the broker.
func New(o Options) (*Broker, error) {
	if o.URL == "" {
		return nil, errors.New("rabbitmq: Options.URL is required")
	}
	if o.Partitions <= 0 {
		o.Partitions = 4
	}
	if o.ExchangePrefix == "" {
		o.ExchangePrefix = "graft."
	}
	if o.Heartbeat <= 0 {
		o.Heartbeat = 10 * time.Second
	}
	if o.ConnectionName == "" {
		o.ConnectionName = "graft"
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	b := &Broker{o: o, log: o.Logger.With("component", "rabbitmq"), gen: make(chan struct{}), done: make(chan struct{})}
	conn, err := b.dial()
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: connecting to %s: %w", redact(o.URL), err)
	}
	b.conn = conn
	go b.watch(conn)
	return b, nil
}

func (b *Broker) dial() (*amqp.Connection, error) {
	cfg := amqp.Config{Heartbeat: b.o.Heartbeat, Locale: "en_US", TLSClientConfig: b.o.TLS,
		Properties: amqp.Table{"connection_name": b.o.ConnectionName}}
	user, pass := b.o.Username, b.o.Password
	if b.o.creds != nil {
		user, pass = b.o.creds.get()
	}
	if user != "" || pass != "" {
		cfg.SASL = []amqp.Authentication{&amqp.PlainAuth{Username: user, Password: pass}}
	}
	return amqp.DialConfig(b.o.URL, cfg)
}

// watch waits for the connection to fail, then reconnects with backoff and
// tells everyone waiting on the generation channel.
func (b *Broker) watch(conn *amqp.Connection) {
	lost := conn.NotifyClose(make(chan *amqp.Error, 1))
	select {
	case <-b.done:
		return
	case err := <-lost:
		b.log.Warn("connection lost; reconnecting", "error", err)
	}
	wait := 500 * time.Millisecond
	for {
		select {
		case <-b.done:
			return
		case <-time.After(wait):
		}
		c, err := b.dial()
		if err != nil {
			b.log.Warn("reconnecting failed; retrying", "error", err, "retry_in", wait)
			wait = min(2*wait, 30*time.Second)
			continue
		}
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			_ = c.Close()
			return
		}
		b.conn = c
		old := b.gen
		b.gen = make(chan struct{})
		b.mu.Unlock()
		b.declared.Clear()
		close(old)
		b.log.Info("reconnected")
		go b.watch(c)
		return
	}
}

// connection returns the current connection and the channel closed when it
// is replaced.
func (b *Broker) connection() (*amqp.Connection, chan struct{}, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, nil, messaging.ErrClosed
	}
	return b.conn, b.gen, nil
}

// HealthName and HealthCheck make the broker part of readiness (graft.HealthChecker).
func (b *Broker) HealthName() string { return "rabbitmq" }

// HealthCheck reports whether the connection is open.
func (b *Broker) HealthCheck(context.Context) error {
	conn, _, err := b.connection()
	if err != nil {
		return err
	}
	if conn.IsClosed() {
		return errors.New("rabbitmq: the connection is down (reconnecting)")
	}
	return nil
}

// Close closes the connection. Subscriptions should be closed first.
func (b *Broker) Close(context.Context) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	close(b.done)
	conn := b.conn
	b.mu.Unlock()
	if b.o.stopRotation != nil {
		b.o.stopRotation()
	}
	if conn.IsClosed() {
		return nil
	}
	return conn.Close()
}

func (b *Broker) exchange(topic string) string { return b.o.ExchangePrefix + topic }

func (b *Broker) queue(topic, group string, p int) string {
	return b.o.ExchangePrefix + topic + "." + group + "." + strconv.Itoa(p)
}

// queueArgs make a queue that survives restarts and is replicated (quorum),
// counts deliveries, never drops a message for being redelivered too often
// (Graft dead-letters by its own attempt count), and has one active consumer.
var queueArgs = amqp.Table{"x-queue-type": "quorum", "x-single-active-consumer": true, "x-delivery-limit": int64(-1)}

// dlqArgs are queueArgs without the single active consumer: dead letters need
// no order, and RabbitMQ only lets Browse (basic.get) read such a queue.
var dlqArgs = amqp.Table{"x-queue-type": "quorum", "x-delivery-limit": int64(-1)}

func (b *Broker) declareExchange(ch *amqp.Channel, topic string) error {
	if _, ok := b.declared.Load("x:" + topic); ok {
		return nil
	}
	if err := ch.ExchangeDeclare(b.exchange(topic), amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
		return fmt.Errorf("rabbitmq: declaring the exchange of %q: %w", topic, err)
	}
	b.declared.Store("x:"+topic, struct{}{})
	return nil
}

// declareGroup declares a group's partition queues and binds them.
func (b *Broker) declareGroup(ch *amqp.Channel, topic, group string) error {
	key := "g:" + topic + "\x00" + group
	if _, ok := b.declared.Load(key); ok {
		return nil
	}
	if err := b.declareExchange(ch, topic); err != nil {
		return err
	}
	for p := range b.o.Partitions {
		q := b.queue(topic, group, p)
		if len(q) > 255 {
			return fmt.Errorf("rabbitmq: queue name %q is longer than RabbitMQ's 255 bytes: use a shorter topic or group", q)
		}
		args := queueArgs
		if group == dlqGroup {
			args = dlqArgs
		}
		if _, err := ch.QueueDeclare(q, true, false, false, false, args); err != nil {
			return fmt.Errorf("rabbitmq: declaring queue %s: %w", q, err)
		}
		if err := ch.QueueBind(q, strconv.Itoa(p), b.exchange(topic), false, nil); err != nil {
			return fmt.Errorf("rabbitmq: binding queue %s: %w", q, err)
		}
	}
	b.declared.Store(key, struct{}{})
	return nil
}

func (b *Broker) partitionFor(key string) int {
	if key == "" {
		return int((b.rr.Add(1) - 1) % uint64(b.o.Partitions))
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % uint32(b.o.Partitions))
}

func isDLQ(topic string) bool { return strings.HasSuffix(topic, ".dlq") }

// Publish implements messaging.Publisher. The messages are sent with
// publisher confirms and Publish returns once the broker confirmed them all
// (stored on a quorum of nodes). A connection failure is retried once on the
// new connection: a message may then be stored twice (at-least-once; Graft's
// message id lets consumers deduplicate).
func (b *Broker) Publish(ctx context.Context, msgs ...messaging.Message) error {
	for _, m := range msgs {
		if m.Topic == "" {
			return errors.New("messaging: a message needs a topic")
		}
	}
	b.pubMu.Lock()
	defer b.pubMu.Unlock()
	var err error
	for range 2 {
		if err = b.publishOnce(ctx, msgs); err == nil || ctx.Err() != nil || errors.Is(err, messaging.ErrClosed) {
			return err
		}
		b.pubCh = nil
		if !b.waitReconnect(ctx) {
			return err
		}
	}
	return err
}

// waitReconnect waits (up to a few seconds) for a lost connection to be
// replaced; it reports whether one is available.
func (b *Broker) waitReconnect(ctx context.Context) bool {
	conn, gen, err := b.connection()
	if err != nil {
		return false
	}
	if !conn.IsClosed() {
		return true
	}
	select {
	case <-gen:
		return true
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
	}
	return false
}

func (b *Broker) publishOnce(ctx context.Context, msgs []messaging.Message) error {
	if b.pubCh == nil || b.pubCh.IsClosed() {
		conn, _, err := b.connection()
		if err != nil {
			return err
		}
		ch, err := conn.Channel()
		if err != nil {
			return fmt.Errorf("rabbitmq: opening a channel: %w", err)
		}
		if err := ch.Confirm(false); err != nil {
			_ = ch.Close()
			return fmt.Errorf("rabbitmq: enabling publisher confirms: %w", err)
		}
		b.pubCh = ch
	}
	ch := b.pubCh
	confirms := make([]*amqp.DeferredConfirmation, 0, len(msgs))
	for _, m := range msgs {
		if err := b.declareExchange(ch, m.Topic); err != nil {
			return err
		}
		if isDLQ(m.Topic) { // dead letters are kept even before anyone reads them
			if err := b.declareGroup(ch, m.Topic, dlqGroup); err != nil {
				return err
			}
		}
		pub := amqp.Publishing{DeliveryMode: amqp.Persistent, Body: append([]byte(nil), m.Body...), Headers: amqp.Table{}}
		for k, v := range m.Headers {
			pub.Headers[k] = v
		}
		if m.Key != "" {
			pub.Headers[keyHeader] = m.Key
		}
		if id := m.Headers[messaging.HeaderID]; id != "" {
			pub.MessageId = id
		}
		dc, err := ch.PublishWithDeferredConfirmWithContext(ctx, b.exchange(m.Topic), strconv.Itoa(b.partitionFor(m.Key)), false, false, pub)
		if err != nil {
			return fmt.Errorf("rabbitmq: publishing to %q: %w", m.Topic, err)
		}
		confirms = append(confirms, dc)
	}
	for i, dc := range confirms {
		ok, err := dc.WaitContext(ctx)
		if err != nil {
			return fmt.Errorf("rabbitmq: waiting for the confirm of a message to %q: %w", msgs[i].Topic, err)
		}
		if !ok {
			return fmt.Errorf("rabbitmq: the broker refused a message to %q (nack)", msgs[i].Topic)
		}
	}
	return nil
}

// Subscribe implements messaging.Broker. StartAt has no effect: a group's
// queues receive messages from the moment they are first declared (see the
// package documentation).
func (b *Broker) Subscribe(ctx context.Context, spec messaging.SubscribeSpec, h messaging.Handler) (messaging.Subscription, error) {
	if spec.Topic == "" || spec.Group == "" {
		return nil, errors.New("messaging: a subscription needs a topic and a group")
	}
	if spec.MaxInFlight <= 0 {
		spec.MaxInFlight = 1
	}
	group := spec.Group
	if isDLQ(spec.Topic) {
		group = dlqGroup
	}
	// Declare now, so a configuration problem is returned here.
	conn, _, err := b.connection()
	if err != nil {
		return nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("rabbitmq: opening a channel: %w", err)
	}
	err = b.declareGroup(ch, spec.Topic, group)
	_ = ch.Close()
	if err != nil {
		return nil, err
	}
	s := &subscription{b: b, spec: spec, group: group, h: h, slots: make(chan struct{}, spec.MaxInFlight),
		chans: make([]*amqp.Channel, b.o.Partitions), ready: make(chan struct{}, b.o.Partitions)}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	for p := range b.o.Partitions {
		s.loops.Add(1)
		go s.partition(p)
	}
	// Return once every partition is consuming (or the first attempt failed),
	// so a message published after Subscribe returns is not missed.
	deadline := time.After(10 * time.Second)
wait:
	for range b.o.Partitions {
		select {
		case <-s.ready:
		case <-deadline:
			break wait
		}
	}
	go func() { // a cancelled subscribe context ends the subscription
		select {
		case <-ctx.Done():
			s.cancel()
		case <-s.ctx.Done():
		}
	}()
	return s, nil
}

type subscription struct {
	b     *Broker
	spec  messaging.SubscribeSpec
	group string
	h     messaging.Handler

	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	loops  sync.WaitGroup
	ready  chan struct{}

	mu    sync.Mutex
	chans []*amqp.Channel // per partition, while consuming
}

// partition consumes one partition queue, reopening the channel after a
// failure, until the subscription is closed.
func (s *subscription) partition(p int) {
	defer s.loops.Done()
	signalled := false
	signal := func() {
		if !signalled {
			signalled = true
			s.ready <- struct{}{}
		}
	}
	defer signal()
	q := s.b.queue(s.spec.Topic, s.group, p)
	for s.ctx.Err() == nil {
		conn, gen, err := s.b.connection()
		if err != nil {
			return // broker closed
		}
		ch, err := conn.Channel()
		if err == nil {
			err = ch.Qos(1, 0, false) // one message at a time per partition: order, and honest delivery counts
		}
		var deliveries <-chan amqp.Delivery
		if err == nil {
			err = s.b.declareGroup(ch, s.spec.Topic, s.group)
		}
		if err == nil {
			deliveries, err = ch.Consume(q, consumerTag(), false, false, false, false, amqp.Table{"x-priority": randomPriority()})
		}
		if err != nil {
			if ch != nil {
				_ = ch.Close()
			}
			signal()
			s.b.log.Warn("consuming failed; retrying", "queue", q, "error", err)
			select { // after a reconnect, or a pause
			case <-gen:
			case <-time.After(time.Second):
			case <-s.ctx.Done():
			}
			continue
		}
		s.mu.Lock()
		s.chans[p] = ch
		s.mu.Unlock()
		signal()
		s.consume(p, deliveries)
		s.mu.Lock()
		s.chans[p] = nil
		s.mu.Unlock()
		_ = ch.Close() // anything delivered and not acknowledged goes back to the queue
	}
}

func (s *subscription) consume(p int, deliveries <-chan amqp.Delivery) {
	for {
		select {
		case <-s.ctx.Done():
			return
		case d, ok := <-deliveries:
			if !ok {
				return // the channel or connection closed: partition() reopens it
			}
			select { // a free in-flight slot: backpressure
			case s.slots <- struct{}{}:
			case <-s.ctx.Done():
				return // closing the channel returns d to the queue
			}
			s.handle(p, d)
		}
	}
}

func (s *subscription) handle(p int, d amqp.Delivery) {
	m := messaging.Message{Topic: s.spec.Topic, Partition: p, Body: d.Body}
	for k, v := range d.Headers {
		var str string
		switch x := v.(type) {
		case string:
			str = x
		case []byte:
			str = string(x)
		default:
			continue
		}
		if k == keyHeader {
			m.Key = str
			continue
		}
		if strings.HasPrefix(k, "x-") { // the broker's bookkeeping (x-delivery-count, x-death ...)
			continue
		}
		if m.Headers == nil {
			m.Headers = map[string]string{}
		}
		m.Headers[k] = str
	}
	attempt := 1
	switch n := d.Headers["x-delivery-count"].(type) {
	case int64:
		attempt = int(n) + 1
	case int32:
		attempt = int(n) + 1
	}
	var settled atomic.Bool
	settle := func(fn func() error) error {
		if !settled.CompareAndSwap(false, true) {
			return nil
		}
		defer func() { <-s.slots }()
		return fn()
	}
	ack := func() error { return settle(func() error { return d.Ack(false) }) }
	nack := func() error { return settle(func() error { return d.Nack(false, true) }) }
	s.h(s.ctx, messaging.NewDelivery(m, attempt, ack, nack))
	_ = nack() // a handler that returned without acking or nacking: redeliver
}

// Close implements messaging.Subscription.
func (s *subscription) Close(ctx context.Context) error {
	s.cancel()
	finished := make(chan struct{})
	go func() { s.loops.Wait(); close(finished) }()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		// A handler is still running: close its channel, which returns its
		// message to the queue for another member.
		s.mu.Lock()
		for _, ch := range s.chans {
			if ch != nil {
				_ = ch.Close()
			}
		}
		s.mu.Unlock()
		return fmt.Errorf("messaging: subscription did not drain before the deadline: %w", ctx.Err())
	}
}

// Browse returns up to limit messages of a dead-letter topic without removing
// them (messaging.Browser): they are read, then returned to the queue.
func (b *Broker) Browse(ctx context.Context, topic string, limit int) ([]messaging.Message, error) {
	if !isDLQ(topic) {
		return nil, fmt.Errorf("rabbitmq: only dead-letter topics (<topic>.dlq) can be browsed")
	}
	conn, _, err := b.connection()
	if err != nil {
		return nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		return nil, err
	}
	defer ch.Close() // returns every message read below to its queue
	if err := b.declareGroup(ch, topic, dlqGroup); err != nil {
		return nil, err
	}
	var out []messaging.Message
	for p := 0; p < b.o.Partitions && len(out) < limit; p++ {
		for len(out) < limit && ctx.Err() == nil {
			d, ok, err := ch.Get(b.queue(topic, dlqGroup, p), false)
			if err != nil {
				return nil, err
			}
			if !ok {
				break
			}
			s := &subscription{spec: messaging.SubscribeSpec{Topic: topic}}
			var got messaging.Message
			s.h = func(_ context.Context, del messaging.Delivery) { got = del.Message }
			s.slots = make(chan struct{}, 1)
			s.slots <- struct{}{}
			s.ctx = ctx
			d.Acknowledger = noAck{} // keep it: the deferred Close returns it
			s.handle(p, d)
			out = append(out, got)
		}
	}
	return out, ctx.Err()
}

// noAck leaves a browsed message unsettled, so closing the channel returns it.
type noAck struct{}

func (noAck) Ack(uint64, bool) error        { return nil }
func (noAck) Nack(uint64, bool, bool) error { return nil }
func (noAck) Reject(uint64, bool) error     { return nil }

func consumerTag() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "graft-" + hex.EncodeToString(b[:])
}

// randomPriority spreads a group's partitions over its members: each member
// consumes every partition with its own random priority, and RabbitMQ makes
// the highest one the partition's active consumer.
func randomPriority() int32 {
	n, _ := rand.Int(rand.Reader, big.NewInt(1000))
	return int32(n.Int64()) + 1
}

// redact hides the password of a URL for messages.
func redact(u string) string {
	at := strings.LastIndex(u, "@")
	scheme := strings.Index(u, "://")
	if at < 0 || scheme < 0 || at < scheme {
		return u
	}
	creds := u[scheme+3 : at]
	if user, _, ok := strings.Cut(creds, ":"); ok {
		return u[:scheme+3] + user + ":***" + u[at:]
	}
	return u
}
