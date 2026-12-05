// Package kafka is a messaging.Broker backed by Apache Kafka, built on the
// pure-Go franz-go client.
//
// Mapping: a topic is a Kafka topic; a message key selects the partition, so
// messages with one key stay in order; a consumer group is a Kafka consumer
// group, with Kafka's own partition assignment, so a partition is only ever
// processed by one member at a time and in order.
//
// Offsets are committed only after a message is acknowledged, in order per
// partition, so a crash or a close with work in flight redelivers it to the
// group. Commits are batched (every AckInterval and at rebalance and close), so
// a crash right after an ack can redeliver the last few acknowledged messages:
// delivery is at-least-once, and handlers must be idempotent.
//
// Kafka does not count deliveries, so Delivery.Attempt is 1 for the first
// delivery this process makes and rises only for in-process redeliveries.
package kafka

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/Octophyn/graft/messaging"
)

// Options configures the broker.
type Options struct {
	// Brokers is the list of seed brokers, "host:port". Required.
	Brokers []string
	// ClientID identifies this application to Kafka (default "graft").
	ClientID string
	// Partitions and ReplicationFactor are used when the driver creates a missing
	// topic (defaults 4 and 1). Topic creation is skipped with
	// DisableTopicCreation, for clusters where an operator owns topics.
	Partitions        int
	ReplicationFactor int
	// DisableTopicCreation stops the driver creating topics it needs.
	DisableTopicCreation bool
	// AckInterval is how often acknowledged offsets are committed (default 1s).
	AckInterval time.Duration
	// SessionTimeout is the consumer group session timeout (default 10s).
	SessionTimeout time.Duration
	// TLS enables TLS to the brokers.
	TLS *tls.Config
	// Extra adds franz-go client options (SASL, dialers, logging...).
	Extra []kgo.Opt
	// Logger receives driver diagnostics (default: discard).
	Logger *slog.Logger

	// rotating is the SASL mechanism that follows secret rotation, and
	// stopRotation unregisters its hook (both set by OptionsFromSection).
	rotating     *rotatingMech
	stopRotation func()
}

// Broker implements messaging.Broker over Kafka.
type Broker struct {
	o        Options
	producer *kgo.Client
	log      *slog.Logger
	topics   sync.Map // topics known to exist
}

// New connects the producer and returns the broker.
func New(o Options) (*Broker, error) {
	if len(o.Brokers) == 0 {
		return nil, errors.New("kafka: Options.Brokers is required")
	}
	if o.ClientID == "" {
		o.ClientID = "graft"
	}
	if o.Partitions <= 0 {
		o.Partitions = 4
	}
	if o.ReplicationFactor <= 0 {
		o.ReplicationFactor = 1
	}
	if o.AckInterval <= 0 {
		o.AckInterval = time.Second
	}
	if o.SessionTimeout <= 0 {
		o.SessionTimeout = 10 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	cl, err := kgo.NewClient(append(o.baseOpts(), kgo.RequiredAcks(kgo.AllISRAcks()), kgo.RecordDeliveryTimeout(30*time.Second))...)
	if err != nil {
		return nil, fmt.Errorf("kafka: creating producer: %w", err)
	}
	return &Broker{o: o, producer: cl, log: o.Logger}, nil
}

func (o Options) baseOpts() []kgo.Opt {
	opts := []kgo.Opt{kgo.SeedBrokers(o.Brokers...), kgo.ClientID(o.ClientID)}
	if o.TLS != nil {
		opts = append(opts, kgo.DialTLSConfig(o.TLS))
	}
	return append(opts, o.Extra...)
}

// HealthName and HealthCheck make the broker part of readiness (graft.HealthChecker).
func (b *Broker) HealthName() string { return "kafka" }

func (b *Broker) HealthCheck(ctx context.Context) error { return b.producer.Ping(ctx) }

// Close closes the producer, flushing buffered records.
func (b *Broker) Close(ctx context.Context) error {
	_ = b.producer.Flush(ctx)
	b.producer.Close()
	if b.o.stopRotation != nil {
		b.o.stopRotation()
	}
	return nil
}

// ensureTopic creates the topic once if it does not exist.
func (b *Broker) ensureTopic(ctx context.Context, topic string) error {
	if b.o.DisableTopicCreation {
		return nil
	}
	if _, ok := b.topics.Load(topic); ok {
		return nil
	}
	req := kmsg.NewPtrCreateTopicsRequest()
	t := kmsg.NewCreateTopicsRequestTopic()
	t.Topic, t.NumPartitions, t.ReplicationFactor = topic, int32(b.o.Partitions), int16(b.o.ReplicationFactor)
	req.Topics = append(req.Topics, t)
	resp, err := req.RequestWith(ctx, b.producer)
	if err != nil {
		return fmt.Errorf("kafka: creating topic %q: %w", topic, err)
	}
	for _, r := range resp.Topics {
		if err := kerr.ErrorForCode(r.ErrorCode); err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
			return fmt.Errorf("kafka: creating topic %q: %w", topic, err)
		}
	}
	b.topics.Store(topic, struct{}{})
	return nil
}

// Publish implements messaging.Publisher. It returns once the brokers have
// acknowledged every record (all in-sync replicas), in order, or when ctx
// ends. A publish cut short by ctx returns its error, and the records may
// still be delivered once the brokers are reachable: delivery is at least
// once, never silently dropped.
func (b *Broker) Publish(ctx context.Context, msgs ...messaging.Message) error {
	recs := make([]*kgo.Record, 0, len(msgs))
	for _, m := range msgs {
		if m.Topic == "" {
			return errors.New("messaging: a message needs a topic")
		}
		if err := b.ensureTopic(ctx, m.Topic); err != nil {
			return err
		}
		r := &kgo.Record{Topic: m.Topic, Value: append([]byte(nil), m.Body...)}
		if m.Key != "" {
			r.Key = []byte(m.Key)
		}
		for k, v := range m.Headers {
			r.Headers = append(r.Headers, kgo.RecordHeader{Key: k, Value: []byte(v)})
		}
		recs = append(recs, r)
	}
	if len(recs) == 0 {
		return nil
	}
	// Not ProduceSync: while the brokers are unreachable it waits for the
	// records' outcome well past ctx's deadline, so a request that publishes
	// during an outage would hang instead of failing.
	var remaining atomic.Int64
	remaining.Store(int64(len(recs)))
	done, errc := make(chan struct{}), make(chan error, 1)
	for _, r := range recs {
		b.producer.Produce(ctx, r, func(_ *kgo.Record, err error) {
			if err != nil {
				select {
				case errc <- err:
				default:
				}
			}
			if remaining.Add(-1) == 0 {
				close(done)
			}
		})
	}
	select {
	case <-done:
		select {
		case err := <-errc:
			return fmt.Errorf("kafka: publishing: %w", err)
		default:
			return nil
		}
	case <-ctx.Done():
		return fmt.Errorf("kafka: publishing: not acknowledged before the context ended (the records may still be delivered): %w", ctx.Err())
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
	if err := b.ensureTopic(ctx, spec.Topic); err != nil {
		return nil, err
	}
	reset := kgo.NewOffset().AtStart()
	if spec.StartAt == messaging.Latest {
		reset = kgo.NewOffset().AtEnd()
		// Kafka resolves "latest" lazily, after the member has joined, so a message
		// published right after Subscribe returns could be skipped. Pin the group's
		// starting offsets to the partitions' current ends first.
		if err := b.pinLatest(ctx, spec); err != nil {
			return nil, err
		}
	}
	s := &subscription{b: b, spec: spec, h: h, slots: make(chan struct{}, spec.MaxInFlight), workers: map[int32]*worker{}}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	opts := append(b.o.baseOpts(),
		kgo.ConsumerGroup(spec.Group), kgo.ConsumeTopics(spec.Topic), kgo.ConsumeResetOffset(reset),
		kgo.AutoCommitMarks(), kgo.AutoCommitInterval(b.o.AckInterval), kgo.SessionTimeout(b.o.SessionTimeout),
		kgo.HeartbeatInterval(max(b.o.SessionTimeout/3, 100*time.Millisecond)), // must stay well under the session timeout
		kgo.OnPartitionsRevoked(s.onRevoked), kgo.OnPartitionsLost(s.onLost),
	)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		s.cancel()
		return nil, fmt.Errorf("kafka: creating consumer: %w", err)
	}
	s.cl = cl
	s.pollDone = make(chan struct{})
	go s.poll()
	go func() { // a cancelled subscribe context ends the subscription
		select {
		case <-ctx.Done():
			s.cancel()
		case <-s.ctx.Done():
		}
	}()
	return s, nil
}

// pinLatest commits the current end offset for every partition of the topic that
// the group has no committed offset for, so a new group started at Latest begins
// exactly where the topic ends now.
func (b *Broker) pinLatest(ctx context.Context, spec messaging.SubscribeSpec) error {
	adm := kadm.NewClient(b.producer)
	committed, err := adm.FetchOffsets(ctx, spec.Group)
	if err != nil && !errors.Is(err, kerr.GroupIDNotFound) { // a brand-new group has nothing committed
		return fmt.Errorf("kafka: reading committed offsets of group %q: %w", spec.Group, err)
	}
	ends, err := adm.ListEndOffsets(ctx, spec.Topic)
	if err != nil {
		return fmt.Errorf("kafka: reading end offsets of %q: %w", spec.Topic, err)
	}
	pin := kadm.Offsets{}
	ends.Each(func(o kadm.ListedOffset) {
		if o.Err != nil {
			return
		}
		if _, has := committed.Lookup(o.Topic, o.Partition); !has {
			pin.AddOffset(o.Topic, o.Partition, o.Offset, -1)
		}
	})
	if len(pin) == 0 {
		return nil
	}
	if _, err := adm.CommitOffsets(ctx, spec.Group, pin); err != nil {
		return fmt.Errorf("kafka: pinning the start of group %q: %w", spec.Group, err)
	}
	return nil
}

type subscription struct {
	b    *Broker
	spec messaging.SubscribeSpec
	h    messaging.Handler
	cl   *kgo.Client

	ctx      context.Context
	cancel   context.CancelFunc
	slots    chan struct{}
	pollDone chan struct{}
	queued   atomic.Int64

	mu      sync.Mutex
	workers map[int32]*worker
	closed  bool
}

// poll feeds fetched records to the partition workers, never holding more than
// about 2x MaxInFlight undelivered records in memory (backpressure: when the
// handlers are slow, fetching pauses and the broker holds the backlog).
func (s *subscription) poll() {
	defer close(s.pollDone)
	maxQueued := int64(2 * s.spec.MaxInFlight)
	for s.ctx.Err() == nil {
		if s.queued.Load() >= maxQueued {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		fetches := s.cl.PollRecords(s.ctx, s.spec.MaxInFlight)
		if fetches.IsClientClosed() {
			return
		}
		fetches.EachError(func(topic string, p int32, err error) {
			if s.ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				s.b.log.Warn("kafka fetch error", "topic", topic, "partition", p, "error", err)
			}
		})
		fetches.EachRecord(func(r *kgo.Record) { s.enqueue(r) })
	}
}

func (s *subscription) enqueue(r *kgo.Record) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	w := s.workers[r.Partition]
	if w == nil {
		w = &worker{s: s, wake: make(chan struct{}, 1), stopCh: make(chan struct{}), stopped: make(chan struct{})}
		s.workers[r.Partition] = w
		go w.run()
	}
	s.mu.Unlock()
	w.push(r)
}

// stopPartitions stops the workers for partitions (waiting for their in-flight
// handler) and forgets them.
func (s *subscription) stopPartitions(ps []int32) {
	s.mu.Lock()
	var ws []*worker
	for _, p := range ps {
		if w := s.workers[p]; w != nil {
			ws = append(ws, w)
			delete(s.workers, p)
		}
	}
	s.mu.Unlock()
	for _, w := range ws {
		w.stop()
	}
}

// onRevoked runs at a rebalance: finish what is in flight for the partitions
// being taken away and commit it, so the next owner continues from the right place.
func (s *subscription) onRevoked(ctx context.Context, cl *kgo.Client, revoked map[string][]int32) {
	for _, ps := range revoked {
		s.stopPartitions(ps)
	}
	if err := cl.CommitMarkedOffsets(ctx); err != nil && ctx.Err() == nil {
		s.b.log.Warn("kafka commit at rebalance failed", "error", err)
	}
}

// onLost runs when the group session was lost: other members already own the
// partitions, so just stop (nothing can be committed).
func (s *subscription) onLost(_ context.Context, _ *kgo.Client, lost map[string][]int32) {
	for _, ps := range lost {
		s.stopPartitions(ps)
	}
}

// worker processes one partition's records strictly in order.
type worker struct {
	s       *subscription
	mu      sync.Mutex
	queue   []*kgo.Record
	wake    chan struct{}
	stopCh  chan struct{}
	stopped chan struct{}
	once    sync.Once
}

func (w *worker) push(r *kgo.Record) {
	w.mu.Lock()
	w.queue = append(w.queue, r)
	w.mu.Unlock()
	w.s.queued.Add(1)
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *worker) stop() {
	w.once.Do(func() { close(w.stopCh) })
	<-w.stopped
}

func (w *worker) next() *kgo.Record {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.queue) == 0 {
		return nil
	}
	r := w.queue[0]
	w.queue = w.queue[1:]
	return r
}

func (w *worker) run() {
	defer close(w.stopped)
	for {
		r := w.next()
		if r == nil {
			select {
			case <-w.wake:
				continue
			case <-w.stopCh:
				w.drop()
				return
			case <-w.s.ctx.Done():
				w.drop()
				return
			}
		}
		w.s.queued.Add(-1)
		if !w.handle(r) {
			w.drop()
			return
		}
	}
}

// drop discards records that were never delivered: they are uncommitted, so the
// partition's next owner receives them.
func (w *worker) drop() {
	w.mu.Lock()
	n := len(w.queue)
	w.queue = nil
	w.mu.Unlock()
	w.s.queued.Add(int64(-n))
}

// handle delivers one record until it is acknowledged. It returns false when the
// subscription is stopping and the record was left unacknowledged.
func (w *worker) handle(r *kgo.Record) bool {
	s := w.s
	select { // a free in-flight slot: backpressure across partitions
	case s.slots <- struct{}{}:
	case <-w.stopCh:
		return false
	case <-s.ctx.Done():
		return false
	}
	defer func() { <-s.slots }()

	m := messaging.Message{Topic: r.Topic, Key: string(r.Key), Body: append([]byte(nil), r.Value...), Partition: int(r.Partition), Offset: r.Offset}
	for _, h := range r.Headers {
		if m.Headers == nil {
			m.Headers = map[string]string{}
		}
		m.Headers[h.Key] = string(h.Value)
	}
	for attempt := 1; ; attempt++ {
		var settled atomic.Int32 // 1 = acked, 2 = nacked
		ack := func() error {
			if settled.CompareAndSwap(0, 1) {
				s.cl.MarkCommitRecords(r) // committed in batches, and at rebalance and close
			}
			return nil
		}
		nack := func() error { settled.CompareAndSwap(0, 2); return nil }
		s.h(s.ctx, messaging.NewDelivery(m, attempt, ack, nack))
		settled.CompareAndSwap(0, 2) // returned without settling: treat as a nack
		switch settled.Load() {
		case 1:
			return true
		default: // nacked: give it back. Kafka cannot redeliver a single record without
			// rewinding the partition, so it is redelivered here, in order, after a
			// short pause, unless we are shutting down (then the next owner gets it).
			select {
			case <-time.After(min(time.Duration(attempt)*20*time.Millisecond, time.Second)):
			case <-w.stopCh:
				return false
			case <-s.ctx.Done():
				return false
			}
		}
	}
}

// Close implements messaging.Subscription.
func (s *subscription) Close(ctx context.Context) error {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	ws := make([]*worker, 0, len(s.workers))
	for _, w := range s.workers {
		ws = append(ws, w)
	}
	s.workers = map[int32]*worker{}
	s.mu.Unlock()

	drained := make(chan struct{})
	go func() {
		<-s.pollDone
		for _, w := range ws {
			w.stop()
		}
		close(drained)
	}()
	var err error
	select {
	case <-drained:
	case <-ctx.Done():
		err = fmt.Errorf("messaging: subscription did not drain before the deadline: %w", ctx.Err())
	}
	// Commit what was acknowledged, then leave the group (Close does) so the
	// partitions move to the other members at once.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if cerr := s.cl.CommitMarkedOffsets(cctx); cerr != nil {
		s.b.log.Warn("kafka commit at close failed", "error", cerr)
	}
	s.cl.Close()
	return err
}
