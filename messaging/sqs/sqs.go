// Package sqs is a messaging.Broker on Amazon SNS and SQS FIFO.
//
// A topic is an SNS FIFO topic; each consumer group is an SQS FIFO queue
// subscribed to it (raw delivery), so every group receives every message. A
// message's key is its FIFO message group: SQS delivers the messages of one
// key in order and never two of them at once, across all members of a group,
// while different keys are processed in parallel. A message without a key is
// its own group. Messages are de-duplicated for five minutes by Graft's
// message id (an outbox retry is stored once).
//
// Delivery.Attempt is SQS's receive count; Nack makes a message visible again
// at once, and the visibility of messages being processed is extended while
// their handler runs.
//
// Everything is encrypted at rest by default: the SNS topic with KMS
// (alias/aws/sns unless sns_kms_key_id names a key of yours) and the queues
// with SQS-managed keys (or sqs_kms_key_id). Each queue's policy lets only its
// topic send to it. The application's AWS identity needs only:
//
//	sns:CreateTopic, sns:Subscribe, sns:Publish            on arn:aws:sns:<region>:<account>:<prefix>*
//	sqs:CreateQueue, sqs:GetQueueAttributes, sqs:SetQueueAttributes,
//	sqs:ReceiveMessage, sqs:DeleteMessage, sqs:ChangeMessageVisibility
//	                                                       on arn:aws:sqs:<region>:<account>:<prefix>*
//	kms:GenerateDataKey, kms:Decrypt                       on the keys, when they are your own
//
// Like RabbitMQ, a queue is not a log: a group receives messages from the
// moment its queue is subscribed, whatever SubscribeSpec.StartAt says, and a
// topic with no queue drops what is published to it. Dead-letter topics
// ("<topic>.dlq") get their queue when the first dead letter is published, so
// dead letters are kept (SQS keeps a message for up to 14 days).
//
// Bodies are sent base64-encoded (SNS and SQS carry text), so the largest body
// is about 190 KiB.
package sqs

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/Octophyn/graft/messaging"
)

// Options configures the broker.
type Options struct {
	// AWS is the SDK configuration (region and credentials). Required: build it
	// with config.LoadDefaultConfig, or use OptionsFromSection.
	AWS aws.Config
	// Endpoint overrides the SNS and SQS endpoints: VPC interface endpoints,
	// or an emulator in tests.
	Endpoint string
	// Prefix starts every topic and queue name (default "graft-"), which is
	// also how IAM policies can be scoped to Graft's resources.
	Prefix string
	// VisibilityTimeout is how long a received message is hidden from other
	// consumers (default 30s); it is extended while the handler runs.
	VisibilityTimeout time.Duration
	// WaitTime is the long-polling wait of each receive (default 10s, at most 20s).
	WaitTime time.Duration
	// SNSKMSKeyID encrypts topics (default "alias/aws/sns", the AWS-managed key).
	SNSKMSKeyID string
	// SQSKMSKeyID encrypts queues with a KMS key of yours; empty uses
	// SQS-managed encryption (SSE-SQS).
	SQSKMSKeyID string
	// Logger receives driver diagnostics (default: discard).
	Logger *slog.Logger
}

const (
	dlqGroup       = "graft-dlq"
	headersAttr    = "graft-headers" // every header in one attribute: SNS and SQS allow only ten
	keyHeader      = "x-graft-key"
	maxNameQueue   = 80
	maxNameTopic   = 256
	fifoSuffix     = ".fifo"
	maxBatch       = 10
	maxReceiveWait = 20 * time.Second
)

// Broker implements messaging.Broker over SNS and SQS.
type Broker struct {
	o   Options
	log *slog.Logger
	sns *sns.Client
	sqs *sqs.Client

	topics sync.Map // topic -> topic ARN
	queues sync.Map // topic + "\x00" + group -> queue URL
	mu     sync.Mutex
	closed bool
}

// New returns the broker. It makes no call until the first publish or subscribe.
func New(o Options) (*Broker, error) {
	if o.AWS.Region == "" {
		return nil, errors.New("sqs: no AWS region: set messaging.sqs.region or AWS_REGION")
	}
	if o.Prefix == "" {
		o.Prefix = "graft-"
	}
	if o.VisibilityTimeout <= 0 {
		o.VisibilityTimeout = 30 * time.Second
	}
	if o.WaitTime <= 0 {
		o.WaitTime = 10 * time.Second
	}
	o.WaitTime = min(o.WaitTime, maxReceiveWait)
	if o.SNSKMSKeyID == "" {
		o.SNSKMSKeyID = "alias/aws/sns"
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	b := &Broker{o: o, log: o.Logger.With("component", "sqs")}
	b.sns = sns.NewFromConfig(o.AWS, func(so *sns.Options) {
		if o.Endpoint != "" {
			so.BaseEndpoint = aws.String(o.Endpoint)
		}
	})
	b.sqs = sqs.NewFromConfig(o.AWS, func(so *sqs.Options) {
		if o.Endpoint != "" {
			so.BaseEndpoint = aws.String(o.Endpoint)
		}
	})
	return b, nil
}

// Close implements messaging.Broker. Subscriptions should be closed first.
func (b *Broker) Close(context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

func (b *Broker) isClosed() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.closed }

// HealthName and HealthCheck make the broker part of readiness (graft.HealthChecker).
func (b *Broker) HealthName() string { return "sqs" }

// HealthCheck reads the attributes of one of the broker's queues (a permission
// it already needs); with no queue yet it has nothing to check.
func (b *Broker) HealthCheck(ctx context.Context) error {
	var url string
	b.queues.Range(func(_, v any) bool { url = v.(string); return false })
	if url == "" {
		return nil
	}
	_, err := b.sqs.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: aws.String(url),
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameApproximateNumberOfMessages}})
	return err
}

func sanitize(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('-')
		}
	}
	return sb.String()
}

// name builds a FIFO resource name within max: the readable parts, cut to
// fit, then a hash of the full parts so "a.b" and "a_b" stay apart.
func (b *Broker) name(max int, parts ...string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.Join(parts, "\x00")))
	tail := fmt.Sprintf("-%08x%s", h.Sum32(), fifoSuffix)
	base := b.o.Prefix + sanitize(strings.Join(parts, "-"))
	if room := max - len(tail); len(base) > room {
		base = base[:room]
	}
	return base + tail
}

func isDLQ(topic string) bool { return strings.HasSuffix(topic, ".dlq") }

// ensureTopic creates the topic's SNS FIFO topic on first use (CreateTopic is
// idempotent) and returns its ARN.
func (b *Broker) ensureTopic(ctx context.Context, topic string) (string, error) {
	if v, ok := b.topics.Load(topic); ok {
		return v.(string), nil
	}
	out, err := b.sns.CreateTopic(ctx, &sns.CreateTopicInput{Name: aws.String(b.name(maxNameTopic, topic)), Attributes: map[string]string{
		"FifoTopic": "true", "ContentBasedDeduplication": "false", "KmsMasterKeyId": b.o.SNSKMSKeyID,
	}})
	if err != nil {
		return "", fmt.Errorf("sqs: creating the SNS topic of %q: %w", topic, err)
	}
	b.topics.Store(topic, *out.TopicArn)
	return *out.TopicArn, nil
}

// ensureQueue creates a group's FIFO queue, lets only the topic send to it,
// and subscribes it to the topic with raw delivery. Every step is idempotent.
func (b *Broker) ensureQueue(ctx context.Context, topic, group string) (string, error) {
	key := topic + "\x00" + group
	if v, ok := b.queues.Load(key); ok {
		return v.(string), nil
	}
	topicARN, err := b.ensureTopic(ctx, topic)
	if err != nil {
		return "", err
	}
	attrs := map[string]string{
		"FifoQueue": "true", "ContentBasedDeduplication": "false",
		"VisibilityTimeout":      strconv.Itoa(int(b.o.VisibilityTimeout.Seconds())),
		"MessageRetentionPeriod": strconv.Itoa(14 * 24 * 3600),
	}
	if b.o.SQSKMSKeyID != "" {
		attrs["KmsMasterKeyId"] = b.o.SQSKMSKeyID
	} else {
		attrs["SqsManagedSseEnabled"] = "true"
	}
	q, err := b.sqs.CreateQueue(ctx, &sqs.CreateQueueInput{QueueName: aws.String(b.name(maxNameQueue, topic, group)), Attributes: attrs})
	if err != nil {
		return "", fmt.Errorf("sqs: creating the queue of %q, group %q: %w", topic, group, err)
	}
	qa, err := b.sqs.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: q.QueueUrl,
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn}})
	if err != nil {
		return "", fmt.Errorf("sqs: reading the queue's ARN: %w", err)
	}
	queueARN := qa.Attributes[string(sqstypes.QueueAttributeNameQueueArn)]
	policy, _ := json.Marshal(map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Sid": "graft-topic-only", "Effect": "Allow", "Principal": map[string]string{"Service": "sns.amazonaws.com"},
			"Action": "sqs:SendMessage", "Resource": queueARN,
			"Condition": map[string]any{"ArnEquals": map[string]string{"aws:SourceArn": topicARN}},
		}},
	})
	if _, err := b.sqs.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{QueueUrl: q.QueueUrl,
		Attributes: map[string]string{"Policy": string(policy)}}); err != nil {
		return "", fmt.Errorf("sqs: setting the queue's policy: %w", err)
	}
	if _, err := b.sns.Subscribe(ctx, &sns.SubscribeInput{TopicArn: aws.String(topicARN), Protocol: aws.String("sqs"),
		Endpoint: aws.String(queueARN), Attributes: map[string]string{"RawMessageDelivery": "true"}, ReturnSubscriptionArn: true}); err != nil {
		return "", fmt.Errorf("sqs: subscribing the queue to the topic: %w", err)
	}
	b.queues.Store(key, *q.QueueUrl)
	return *q.QueueUrl, nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Publish implements messaging.Publisher, ten messages per SNS call; it
// returns once SNS accepted them all.
func (b *Broker) Publish(ctx context.Context, msgs ...messaging.Message) error {
	if b.isClosed() {
		return messaging.ErrClosed
	}
	byTopic := map[string][]messaging.Message{}
	var order []string
	for _, m := range msgs {
		if m.Topic == "" {
			return errors.New("messaging: a message needs a topic")
		}
		if _, ok := byTopic[m.Topic]; !ok {
			order = append(order, m.Topic)
		}
		byTopic[m.Topic] = append(byTopic[m.Topic], m)
	}
	for _, topic := range order {
		arn, err := b.ensureTopic(ctx, topic)
		if err != nil {
			return err
		}
		if isDLQ(topic) { // dead letters are kept even before anyone reads them
			if _, err := b.ensureQueue(ctx, topic, dlqGroup); err != nil {
				return err
			}
		}
		ms := byTopic[topic]
		for start := 0; start < len(ms); start += maxBatch {
			if err := b.publishBatch(ctx, topic, arn, ms[start:min(start+maxBatch, len(ms))]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Broker) publishBatch(ctx context.Context, topic, arn string, ms []messaging.Message) error {
	entries := make([]snstypes.PublishBatchRequestEntry, len(ms))
	for i, m := range ms {
		h := make(map[string]string, len(m.Headers)+1)
		for k, v := range m.Headers {
			h[k] = v
		}
		if m.Key != "" {
			h[keyHeader] = m.Key
		}
		hj, _ := json.Marshal(h)
		id := m.Headers[messaging.HeaderID]
		if id == "" {
			id = newID()
		}
		group := m.Key
		if group == "" {
			group = id // no key: no ordering to keep, so no queueing behind others
		}
		entries[i] = snstypes.PublishBatchRequestEntry{
			Id: aws.String(strconv.Itoa(i)), Message: aws.String(base64.StdEncoding.EncodeToString(m.Body)),
			MessageGroupId: aws.String(group), MessageDeduplicationId: aws.String(id),
			MessageAttributes: map[string]snstypes.MessageAttributeValue{headersAttr: {DataType: aws.String("String"), StringValue: aws.String(string(hj))}},
		}
	}
	out, err := b.sns.PublishBatch(ctx, &sns.PublishBatchInput{TopicArn: aws.String(arn), PublishBatchRequestEntries: entries})
	if err != nil {
		return fmt.Errorf("sqs: publishing to %q: %w", topic, err)
	}
	if len(out.Failed) > 0 {
		f := out.Failed[0]
		return fmt.Errorf("sqs: SNS refused %d message(s) to %q: %s: %s", len(out.Failed), topic, aws.ToString(f.Code), aws.ToString(f.Message))
	}
	return nil
}

// Subscribe implements messaging.Broker. StartAt has no effect (see the
// package documentation).
func (b *Broker) Subscribe(ctx context.Context, spec messaging.SubscribeSpec, h messaging.Handler) (messaging.Subscription, error) {
	if spec.Topic == "" || spec.Group == "" {
		return nil, errors.New("messaging: a subscription needs a topic and a group")
	}
	if b.isClosed() {
		return nil, messaging.ErrClosed
	}
	if spec.MaxInFlight <= 0 {
		spec.MaxInFlight = 1
	}
	group := spec.Group
	if isDLQ(spec.Topic) {
		group = dlqGroup
	}
	url, err := b.ensureQueue(ctx, spec.Topic, group)
	if err != nil {
		return nil, err
	}
	s := &subscription{b: b, spec: spec, url: url, h: h, slots: make(chan struct{}, spec.MaxInFlight), held: map[*held]struct{}{}}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	pollers := min((spec.MaxInFlight+maxBatch-1)/maxBatch, 8)
	for range pollers {
		s.loops.Add(1)
		go s.poll()
	}
	s.loops.Add(1)
	go s.extend()
	go func() {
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
	url  string
	h    messaging.Handler

	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	loops  sync.WaitGroup // pollers and the visibility extender
	work   sync.WaitGroup // message groups being processed

	mu   sync.Mutex
	held map[*held]struct{} // received and not yet settled
}

// held is a received message: its slot is freed when it is settled (deleted,
// or made visible again).
type held struct {
	m       sqstypes.Message
	settled atomic.Bool
}

// reserve takes one in-flight slot (waiting for it), then up to n-1 more if
// free; it returns how many it took, 0 when the subscription is closing.
func (s *subscription) reserve(n int) int {
	select {
	case s.slots <- struct{}{}:
	case <-s.ctx.Done():
		return 0
	}
	got := 1
	for got < n {
		select {
		case s.slots <- struct{}{}:
			got++
		default:
			return got
		}
	}
	return got
}

func (s *subscription) free(n int) {
	for range n {
		<-s.slots
	}
}

func (s *subscription) poll() {
	defer s.loops.Done()
	for s.ctx.Err() == nil {
		n := s.reserve(maxBatch)
		if n == 0 {
			return
		}
		out, err := s.b.sqs.ReceiveMessage(s.ctx, &sqs.ReceiveMessageInput{
			QueueUrl: aws.String(s.url), MaxNumberOfMessages: int32(n), WaitTimeSeconds: int32(s.b.o.WaitTime.Seconds()),
			MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{
				sqstypes.MessageSystemAttributeNameApproximateReceiveCount, sqstypes.MessageSystemAttributeNameMessageGroupId},
			MessageAttributeNames: []string{headersAttr},
		})
		if err != nil {
			s.free(n)
			if s.ctx.Err() == nil {
				s.b.log.Warn("receiving failed; retrying", "topic", s.spec.Topic, "error", err)
				select {
				case <-time.After(time.Second):
				case <-s.ctx.Done():
				}
			}
			continue
		}
		s.free(n - len(out.Messages))
		// The messages of one group (key) come in order and are processed in
		// order, one at a time; different groups run in parallel.
		var groups [][]*held
		index := map[string]int{}
		s.mu.Lock()
		for _, m := range out.Messages {
			hm := &held{m: m}
			s.held[hm] = struct{}{}
			g := m.Attributes[string(sqstypes.MessageSystemAttributeNameMessageGroupId)]
			i, ok := index[g]
			if !ok {
				i = len(groups)
				index[g] = i
				groups = append(groups, nil)
			}
			groups[i] = append(groups[i], hm)
		}
		s.mu.Unlock()
		for _, g := range groups {
			s.work.Add(1)
			go s.runGroup(g)
		}
	}
}

// runGroup processes one group's messages in order. If one is not
// acknowledged, the ones after it are released unprocessed, so the group
// starts again from it.
func (s *subscription) runGroup(ms []*held) {
	defer s.work.Done()
	for i, hm := range ms {
		if s.ctx.Err() != nil || !s.handle(hm) {
			for _, rest := range ms[i+1:] {
				s.release(rest)
			}
			if s.ctx.Err() != nil {
				s.release(hm)
			}
			return
		}
	}
}

// handle runs the handler on one message and reports whether it was acknowledged.
func (s *subscription) handle(hm *held) bool {
	m := messaging.Message{Topic: s.spec.Topic}
	if body, err := base64.StdEncoding.DecodeString(aws.ToString(hm.m.Body)); err == nil {
		m.Body = body
	} else {
		m.Body = []byte(aws.ToString(hm.m.Body)) // not published by Graft: as it is
	}
	if a, ok := hm.m.MessageAttributes[headersAttr]; ok {
		var h map[string]string
		if json.Unmarshal([]byte(aws.ToString(a.StringValue)), &h) == nil {
			m.Key = h[keyHeader]
			delete(h, keyHeader)
			if len(h) > 0 {
				m.Headers = h
			}
		}
	}
	attempt, _ := strconv.Atoi(hm.m.Attributes[string(sqstypes.MessageSystemAttributeNameApproximateReceiveCount)])
	attempt = max(attempt, 1)
	var acked atomic.Bool
	ack := func() error {
		return s.settle(hm, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := s.b.sqs.DeleteMessage(ctx, &sqs.DeleteMessageInput{QueueUrl: aws.String(s.url), ReceiptHandle: hm.m.ReceiptHandle})
			if err == nil {
				acked.Store(true)
			}
			return err
		})
	}
	nack := func() error { return s.settle(hm, func() error { return s.visible(hm) }) }
	s.h(s.ctx, messaging.NewDelivery(m, attempt, ack, nack))
	_ = nack() // a handler that returned without acking or nacking: redeliver
	return acked.Load()
}

// settle runs fn once for hm and frees its slot.
func (s *subscription) settle(hm *held, fn func() error) error {
	if !hm.settled.CompareAndSwap(false, true) {
		return nil
	}
	s.mu.Lock()
	delete(s.held, hm)
	s.mu.Unlock()
	defer s.free(1)
	return fn()
}

// release makes an unprocessed (or abandoned) message visible again.
func (s *subscription) release(hm *held) { _ = s.settle(hm, func() error { return s.visible(hm) }) }

func (s *subscription) visible(hm *held) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.b.sqs.ChangeMessageVisibility(ctx, &sqs.ChangeMessageVisibilityInput{QueueUrl: aws.String(s.url),
		ReceiptHandle: hm.m.ReceiptHandle, VisibilityTimeout: 0})
	return err
}

// extend keeps every held message invisible while it waits or runs.
func (s *subscription) extend() {
	defer s.loops.Done()
	t := time.NewTicker(s.b.o.VisibilityTimeout / 3)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		var entries []sqstypes.ChangeMessageVisibilityBatchRequestEntry
		for hm := range s.held {
			entries = append(entries, sqstypes.ChangeMessageVisibilityBatchRequestEntry{Id: aws.String(strconv.Itoa(len(entries))),
				ReceiptHandle: hm.m.ReceiptHandle, VisibilityTimeout: int32(s.b.o.VisibilityTimeout.Seconds())})
		}
		s.mu.Unlock()
		for start := 0; start < len(entries); start += maxBatch {
			ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			_, err := s.b.sqs.ChangeMessageVisibilityBatch(ctx, &sqs.ChangeMessageVisibilityBatchInput{QueueUrl: aws.String(s.url),
				Entries: entries[start:min(start+maxBatch, len(entries))]})
			cancel()
			if err != nil && s.ctx.Err() == nil {
				s.b.log.Warn("extending visibility failed", "topic", s.spec.Topic, "error", err)
			}
		}
	}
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
		s.mu.Lock()
		pending := make([]*held, 0, len(s.held))
		for hm := range s.held {
			pending = append(pending, hm)
		}
		s.mu.Unlock()
		for _, hm := range pending {
			s.release(hm) // another member gets it now, not after the visibility timeout
		}
		return fmt.Errorf("messaging: subscription did not drain before the deadline: %w", ctx.Err())
	}
}

// Browse returns up to limit messages of a dead-letter topic without removing
// them (messaging.Browser): they are received, then made visible again.
func (b *Broker) Browse(ctx context.Context, topic string, limit int) ([]messaging.Message, error) {
	if !isDLQ(topic) {
		return nil, fmt.Errorf("sqs: only dead-letter topics (<topic>.dlq) can be browsed")
	}
	url, err := b.ensureQueue(ctx, topic, dlqGroup)
	if err != nil {
		return nil, err
	}
	s := &subscription{b: b, spec: messaging.SubscribeSpec{Topic: topic}, url: url, slots: make(chan struct{}, 1), held: map[*held]struct{}{}, ctx: ctx}
	var out []messaging.Message
	var taken []*held
	defer func() {
		for _, hm := range taken {
			_ = s.visible(hm)
		}
	}()
	for len(out) < limit {
		r, err := b.sqs.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{QueueUrl: aws.String(url), MaxNumberOfMessages: int32(min(limit-len(out), maxBatch)),
			WaitTimeSeconds: 1, MessageAttributeNames: []string{headersAttr},
			MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{sqstypes.MessageSystemAttributeNameApproximateReceiveCount}})
		if err != nil {
			return nil, err
		}
		if len(r.Messages) == 0 {
			break
		}
		for _, m := range r.Messages {
			hm := &held{m: m}
			taken = append(taken, hm)
			var got messaging.Message
			s.h = func(_ context.Context, d messaging.Delivery) { got = d.Message }
			s.slots <- struct{}{}
			hm.settled.Store(true) // keep it: made visible again by the deferred loop
			s.handle(hm)
			<-s.slots
			out = append(out, got)
		}
	}
	return out, nil
}
