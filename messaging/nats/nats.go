// Package nats is a messaging.Broker backed by NATS JetStream.
//
// Mapping: every topic is a JetStream stream whose subjects are
// "<prefix>.<topic>.<partition>"; a message goes to the partition subject chosen
// by hashing its key, so messages with one key share a subject and keep their
// order. A consumer group is one durable pull consumer per partition with
// MaxAckPending=1: the server itself guarantees that at most one message of a
// partition is out for delivery to the whole group at a time, across every
// member and every process, and that a nacked message is redelivered before the
// next one. That is exactly the contract of messaging.Broker, and it is checked
// by the shared conformance suite (messagingtest) against a real JetStream
// server.
package nats

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/Octophyn/graft/messaging"
)

// Options configures the broker.
type Options struct {
	// URL of the NATS server(s), comma separated. Required.
	URL string
	// Partitions per topic (default 4). It bounds how many messages of one group
	// are processed in parallel, and must not change for a topic once messages
	// exist (it decides which subject a key maps to).
	Partitions int
	// SubjectPrefix namespaces Graft's subjects (default "graft").
	SubjectPrefix string
	// AckWait is how long the server waits for an ack before redelivering
	// (default 30s). Handlers that run longer are kept alive automatically.
	AckWait time.Duration
	// MaxAge bounds how long messages are retained (default: forever).
	MaxAge time.Duration
	// Replicas is the stream replication factor (default 1).
	Replicas int
	// Memory stores streams in memory instead of on disk (tests).
	Memory bool
	// PingInterval (default 20s) and MaxPingsOut (default 3): after
	// MaxPingsOut unanswered pings the connection is dropped and re-dialled,
	// so a server that stops answering is noticed within about a minute
	// (nats.go's own defaults take several minutes).
	PingInterval time.Duration
	MaxPingsOut  int
	// Connect adds nats.go connection options (credentials, TLS, name...).
	Connect []natsgo.Option

	// stopRotation unregisters the credential rotation hook (OptionsFromSection).
	stopRotation func()
}

// Broker implements messaging.Broker over JetStream.
type Broker struct {
	o  Options
	nc *natsgo.Conn
	js jetstream.JetStream

	streams sync.Map // topic -> stream name
	rr      atomic.Uint64
}

const keyHeader = "X-Graft-Key"

// New connects to NATS and returns the broker.
func New(o Options) (*Broker, error) {
	if o.URL == "" {
		return nil, errors.New("nats: Options.URL is required")
	}
	if o.Partitions <= 0 {
		o.Partitions = 4
	}
	if o.SubjectPrefix == "" {
		o.SubjectPrefix = "graft"
	}
	if o.AckWait <= 0 {
		o.AckWait = 30 * time.Second
	}
	if o.Replicas <= 0 {
		o.Replicas = 1
	}
	if o.PingInterval <= 0 {
		o.PingInterval = 20 * time.Second
	}
	if o.MaxPingsOut <= 0 {
		o.MaxPingsOut = 3
	}
	nc, err := natsgo.Connect(o.URL, append([]natsgo.Option{natsgo.Name("graft"), natsgo.MaxReconnects(-1),
		natsgo.PingInterval(o.PingInterval), natsgo.MaxPingsOutstanding(o.MaxPingsOut)}, o.Connect...)...)
	if err != nil {
		return nil, fmt.Errorf("nats: connecting to %s: %w", o.URL, err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	return &Broker{o: o, nc: nc, js: js}, nil
}

// HealthName and HealthCheck make the broker part of readiness (graft.HealthChecker).
func (b *Broker) HealthName() string { return "nats" }

func (b *Broker) HealthCheck(ctx context.Context) error {
	if st := b.nc.Status(); st != natsgo.CONNECTED {
		return fmt.Errorf("nats connection is %s", st)
	}
	_, err := b.js.AccountInfo(ctx)
	return err
}

// Close drains and closes the connection.
func (b *Broker) Close(context.Context) error {
	if b.o.stopRotation != nil {
		b.o.stopRotation()
	}
	if b.nc.IsClosed() {
		return nil
	}
	return b.nc.Drain()
}

func sanitize(s string, keep func(r rune) bool) string {
	var sb strings.Builder
	for _, r := range s {
		if keep(r) {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}

func subjectToken(topic string) string {
	return sanitize(topic, func(r rune) bool {
		return r == '.' || r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
	})
}

func (b *Broker) subject(topic string, partition int) string {
	return b.o.SubjectPrefix + "." + subjectToken(topic) + "." + strconv.Itoa(partition)
}

func streamName(topic string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(topic))
	base := sanitize(topic, func(r rune) bool { return r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' })
	if len(base) > 60 {
		base = base[:60]
	}
	return fmt.Sprintf("GRAFT_%s_%08x", base, h.Sum32()) // the hash keeps "a.b" and "a_b" apart
}

// ensureStream creates the topic's stream on first use.
func (b *Broker) ensureStream(ctx context.Context, topic string) (string, error) {
	if v, ok := b.streams.Load(topic); ok {
		return v.(string), nil
	}
	name := streamName(topic)
	storage := jetstream.FileStorage
	if b.o.Memory {
		storage = jetstream.MemoryStorage
	}
	_, err := b.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: name, Subjects: []string{b.o.SubjectPrefix + "." + subjectToken(topic) + ".*"},
		Retention: jetstream.LimitsPolicy, Storage: storage, MaxAge: b.o.MaxAge, Replicas: b.o.Replicas,
		Duplicates: 2 * time.Minute,
	})
	if err != nil {
		return "", fmt.Errorf("nats: creating stream for %q: %w", topic, err)
	}
	b.streams.Store(topic, name)
	return name, nil
}

func (b *Broker) partitionFor(key string) int {
	if key == "" {
		return int((b.rr.Add(1) - 1) % uint64(b.o.Partitions))
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % uint32(b.o.Partitions))
}

// Publish implements messaging.Publisher. Each message is acknowledged by the
// server before the next is sent, so a batch keeps its order and a returned nil
// means the messages are stored. The message id header is also sent as the
// JetStream Nats-Msg-Id, so a re-publish (an outbox retry) within the server's
// two-minute window is stored once.
func (b *Broker) Publish(ctx context.Context, msgs ...messaging.Message) error {
	for _, m := range msgs {
		if m.Topic == "" {
			return errors.New("messaging: a message needs a topic")
		}
		if _, err := b.ensureStream(ctx, m.Topic); err != nil {
			return err
		}
		nm := natsgo.NewMsg(b.subject(m.Topic, b.partitionFor(m.Key)))
		nm.Data = append([]byte(nil), m.Body...)
		for k, v := range m.Headers {
			nm.Header.Set(k, v)
		}
		if m.Key != "" {
			nm.Header.Set(keyHeader, m.Key)
		}
		var opts []jetstream.PublishOpt
		if id := m.Headers[messaging.HeaderID]; id != "" {
			opts = append(opts, jetstream.WithMsgID(id))
		}
		if _, err := b.js.PublishMsg(ctx, nm, opts...); err != nil {
			return fmt.Errorf("nats: publishing to %q: %w", m.Topic, err)
		}
	}
	return nil
}

func groupToken(group string) string {
	return sanitize(group, func(r rune) bool {
		return r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
	})
}

// consumer returns the durable consumer for (group, partition), creating it
// with the requested start position if the group is new.
func (b *Broker) consumer(ctx context.Context, stream string, spec messaging.SubscribeSpec, partition int) (jetstream.Consumer, error) {
	name := groupToken(spec.Group) + "-p" + strconv.Itoa(partition)
	for attempt := 0; ; attempt++ {
		c, err := b.js.Consumer(ctx, stream, name)
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, jetstream.ErrConsumerNotFound) {
			return nil, err
		}
		policy := jetstream.DeliverAllPolicy
		if spec.StartAt == messaging.Latest {
			policy = jetstream.DeliverNewPolicy
		}
		c, err = b.js.CreateConsumer(ctx, stream, jetstream.ConsumerConfig{
			Durable: name, FilterSubject: b.subject(spec.Topic, partition),
			AckPolicy: jetstream.AckExplicitPolicy, AckWait: b.o.AckWait,
			// One message in flight per partition for the whole group: ordering and
			// the broker contract, enforced by the server.
			MaxAckPending: 1, MaxDeliver: -1, DeliverPolicy: policy,
		})
		if err == nil {
			return c, nil
		}
		if attempt > 3 { // another member created it at the same moment: look it up again
			return nil, err
		}
	}
}

// Subscribe implements messaging.Broker.
func (b *Broker) Subscribe(ctx context.Context, spec messaging.SubscribeSpec, h messaging.Handler) (messaging.Subscription, error) {
	if spec.Topic == "" || spec.Group == "" {
		return nil, errors.New("messaging: a subscription needs a topic and a group")
	}
	if spec.MaxInFlight <= 0 {
		spec.MaxInFlight = 1
	}
	stream, err := b.ensureStream(ctx, spec.Topic)
	if err != nil {
		return nil, err
	}
	s := &subscription{b: b, spec: spec, h: h, slots: make(chan struct{}, spec.MaxInFlight), held: map[*delivery]struct{}{}}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	cons := make([]jetstream.Consumer, b.o.Partitions)
	for p := range cons {
		if cons[p], err = b.consumer(ctx, stream, spec, p); err != nil {
			s.cancel()
			return nil, fmt.Errorf("nats: consumer for %q: %w", spec.Topic, err)
		}
	}
	for p, c := range cons {
		s.loops.Add(1)
		go s.loop(p, c)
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
	b    *Broker
	spec messaging.SubscribeSpec
	h    messaging.Handler

	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	loops  sync.WaitGroup // partition fetch loops
	work   sync.WaitGroup // running handlers (added only by loops)

	mu   sync.Mutex
	held map[*delivery]struct{} // deliveries not yet acked or nacked
}

// loop fetches the partition's messages one at a time. The server will not hand
// out the next until the previous is acked (MaxAckPending=1), which is what
// serialises a partition across the whole group.
func (s *subscription) loop(partition int, c jetstream.Consumer) {
	defer s.loops.Done()
	for s.ctx.Err() == nil {
		batch, err := c.Fetch(1, jetstream.FetchMaxWait(250*time.Millisecond))
		if err != nil {
			if s.ctx.Err() == nil {
				time.Sleep(100 * time.Millisecond)
			}
			continue
		}
		for msg := range batch.Messages() {
			select { // wait for a free in-flight slot: backpressure
			case s.slots <- struct{}{}:
			case <-s.ctx.Done():
				_ = msg.Nak()
				return
			}
			d := newDelivery(s, msg, partition)
			s.mu.Lock()
			s.held[d] = struct{}{}
			s.mu.Unlock()
			s.work.Add(1)
			go s.run(d)
		}
	}
}

type delivery struct {
	s       *subscription
	msg     jetstream.Msg
	m       messaging.Message
	attempt int
	settled atomic.Bool
}

func newDelivery(s *subscription, msg jetstream.Msg, partition int) *delivery {
	m := messaging.Message{Topic: s.spec.Topic, Partition: partition, Body: append([]byte(nil), msg.Data()...)}
	for k, vs := range msg.Headers() {
		if len(vs) == 0 {
			continue
		}
		if k == keyHeader {
			m.Key = vs[0]
			continue
		}
		if strings.HasPrefix(k, "Nats-") { // server bookkeeping (Nats-Msg-Id ...), not the application's
			continue
		}
		if m.Headers == nil {
			m.Headers = map[string]string{}
		}
		m.Headers[k] = vs[0]
	}
	attempt := 1
	if meta, err := msg.Metadata(); err == nil {
		m.Offset = int64(meta.Sequence.Stream)
		attempt = int(meta.NumDelivered)
	}
	return &delivery{s: s, msg: msg, m: m, attempt: attempt}
}

// settle runs fn once, and frees the in-flight slot.
func (d *delivery) settle(fn func() error) error {
	if !d.settled.CompareAndSwap(false, true) {
		return nil
	}
	err := fn()
	d.s.mu.Lock()
	delete(d.s.held, d)
	d.s.mu.Unlock()
	<-d.s.slots
	return err
}

func (s *subscription) run(d *delivery) {
	defer s.work.Done()
	// Keep the message from being redelivered while the handler is still working.
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(s.b.o.AckWait / 3)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if !d.settled.Load() {
					_ = d.msg.InProgress()
				}
			}
		}
	}()
	defer close(stop)

	ack := func() error {
		return d.settle(func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return d.msg.DoubleAck(ctx) // wait for the server to confirm the ack
		})
	}
	nack := func() error { return d.settle(func() error { return d.msg.Nak() }) }
	s.h(s.ctx, messaging.NewDelivery(d.m, d.attempt, ack, nack))
	_ = nack() // a handler that returned without acking or nacking: redeliver
}

// Close implements messaging.Subscription.
func (s *subscription) Close(ctx context.Context) error {
	s.cancel()
	finished := make(chan struct{})
	go func() { s.loops.Wait(); s.work.Wait(); close(finished) }()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		// Hand back whatever is still out so another member gets it promptly,
		// instead of after the server's AckWait.
		s.mu.Lock()
		pending := make([]*delivery, 0, len(s.held))
		for d := range s.held {
			pending = append(pending, d)
		}
		s.mu.Unlock()
		for _, d := range pending {
			d := d
			if d.settled.CompareAndSwap(false, true) {
				_ = d.msg.Nak()
				s.mu.Lock()
				delete(s.held, d)
				s.mu.Unlock()
			}
		}
		return fmt.Errorf("messaging: subscription did not drain before the deadline: %w", ctx.Err())
	}
}
