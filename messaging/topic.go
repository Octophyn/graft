package messaging

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/Octophyn/graft"
)

// Envelope headers. Every message published through a Topic carries them, so
// consumers can correlate, deduplicate and evolve schemas.
const (
	HeaderID          = "graft-message-id"     // unique, stable across redelivery: use it to deduplicate
	HeaderRequestID   = "graft-request-id"     // of whoever published: logs correlate across the async boundary
	HeaderTenant      = "graft-tenant"         // tenant of the publisher, restored for the consumer
	HeaderPublishedAt = "graft-published-at"   // RFC 3339, UTC
	HeaderContentType = "graft-content-type"   // codec identifier, e.g. application/json
	HeaderVersion     = "graft-schema-version" // the topic's schema version
	HeaderType        = "graft-payload-type"   // Go type name of the payload, for humans and tools
	// Set on messages moved to a dead-letter topic.
	HeaderError       = "graft-error"
	HeaderAttempts    = "graft-attempts"
	HeaderSourceTopic = "graft-source-topic"
	HeaderGroup       = "graft-group"
)

// Codec converts a payload to and from bytes.
type Codec[T any] interface {
	Encode(T) ([]byte, error)
	Decode([]byte) (T, error)
	ContentType() string
}

// JSONCodec encodes payloads as JSON (the default).
type JSONCodec[T any] struct{}

func (JSONCodec[T]) Encode(v T) ([]byte, error) { return json.Marshal(v) }
func (JSONCodec[T]) Decode(b []byte) (T, error) {
	var v T
	err := json.Unmarshal(b, &v)
	return v, err
}
func (JSONCodec[T]) ContentType() string { return "application/json" }

// Topic is a typed topic: a name bound to a payload type and a codec. Declare
// it once and use it to publish and to subscribe, so both sides agree on the
// type.
type Topic[T any] struct {
	name    string
	codec   Codec[T]
	version int
}

// TopicOption customises a topic.
type TopicOption[T any] func(*Topic[T])

// WithCodec replaces the JSON codec.
func WithCodec[T any](c Codec[T]) TopicOption[T] { return func(t *Topic[T]) { t.codec = c } }

// WithVersion sets the schema version stamped on every message (default 1).
// Bump it when the payload changes incompatibly; consumers can read it from
// Meta.Headers to handle both versions during a rollout.
func WithVersion[T any](v int) TopicOption[T] { return func(t *Topic[T]) { t.version = v } }

// NewTopic declares a topic.
func NewTopic[T any](name string, opts ...TopicOption[T]) Topic[T] {
	if name == "" {
		panic("messaging: a topic needs a name")
	}
	t := Topic[T]{name: name, codec: JSONCodec[T]{}, version: 1}
	for _, o := range opts {
		o(&t)
	}
	declareTopic(t)
	return t
}

// Name returns the topic name.
func (t Topic[T]) Name() string { return t.name }

// DLQ returns the name of the topic that receives messages this topic's
// consumers could not process.
func (t Topic[T]) DLQ() string { return t.name + ".dlq" }

// PublishOption customises one publish.
type PublishOption func(*publishOpts)

type publishOpts struct {
	key     string
	headers map[string]string
	id      string
}

// Key sets the ordering key: messages with the same key are delivered in order.
func Key(k string) PublishOption { return func(o *publishOpts) { o.key = k } }

// Header adds a custom header.
func Header(k, v string) PublishOption {
	return func(o *publishOpts) {
		if o.headers == nil {
			o.headers = map[string]string{}
		}
		o.headers[k] = v
	}
}

// WithID sets the message id instead of generating one (the outbox uses its row
// id, so a re-publish after a crash carries the same id and can be deduplicated).
func WithID(id string) PublishOption { return func(o *publishOpts) { o.id = id } }

// Message builds the envelope for a payload without publishing it. The outbox
// uses this to store the message in the database first.
func (t Topic[T]) Message(ctx context.Context, v T, opts ...PublishOption) (Message, error) {
	var o publishOpts
	for _, opt := range opts {
		opt(&o)
	}
	body, err := t.codec.Encode(v)
	if err != nil {
		return Message{}, fmt.Errorf("messaging: encoding %s payload: %w", t.name, err)
	}
	if o.id == "" {
		o.id = newID()
	}
	h := map[string]string{
		HeaderID: o.id, HeaderContentType: t.codec.ContentType(), HeaderVersion: strconv.Itoa(t.version),
		HeaderPublishedAt: time.Now().UTC().Format(time.RFC3339Nano), HeaderType: reflect.TypeFor[T]().String(),
	}
	if rid := graft.RequestID(ctx); rid != "" {
		h[HeaderRequestID] = rid
	}
	if tn := graft.TenantFrom(ctx); tn != "" {
		h[HeaderTenant] = tn
	}
	// Trace context travels in the headers, so a consumer (possibly much later,
	// possibly via the outbox) continues the trace of the code that published.
	for k, val := range graft.InjectContext(ctx) {
		h[k] = val
	}
	for k, val := range o.headers {
		h[k] = val
	}
	return Message{Topic: t.name, Key: o.key, Headers: h, Body: body}, nil
}

// Publish encodes v and publishes it.
func (t Topic[T]) Publish(ctx context.Context, p Publisher, v T, opts ...PublishOption) error {
	ctx, span := graft.StartSpan(ctx, graft.SpanProducer, "publish "+t.name, graft.StringAttr("messaging.destination.name", t.name))
	msg, err := t.Message(ctx, v, opts...)
	if err != nil {
		span.End(err)
		return err
	}
	span.SetAttrs(graft.StringAttr("messaging.message.id", msg.Headers[HeaderID]))
	if err := p.Publish(ctx, msg); err != nil {
		err = fmt.Errorf("messaging: publishing to %s: %w", t.name, err)
		span.End(err)
		return err
	}
	span.End(nil)
	return nil
}

// Meta describes the message being handled. Handlers get it from MetaFrom.
type Meta struct {
	ID        string // the envelope id (stable across redelivery): deduplicate on this
	Topic     string
	Group     string
	Key       string
	Partition int
	Offset    int64
	Headers   map[string]string
	// Attempt is the handler attempt for this delivery (1 first, then retries).
	Attempt int
	// Delivery is how many times the broker has delivered the message.
	Delivery int
}

type metaKey struct{}

// MetaFrom returns the metadata of the message being handled.
func MetaFrom(ctx context.Context) (Meta, bool) {
	m, ok := ctx.Value(metaKey{}).(Meta)
	return m, ok
}

func withMeta(ctx context.Context, m Meta) context.Context {
	return context.WithValue(ctx, metaKey{}, m)
}

// WithMetaForTest returns ctx carrying message metadata, as a handler would see
// it. It exists so code that depends on MetaFrom (such as the outbox Inbox) can
// be tested without a broker.
func WithMetaForTest(ctx context.Context, m Meta) context.Context { return withMeta(ctx, m) }
