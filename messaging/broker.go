// Package messaging adds publish/subscribe messaging to a Graft application:
// a small broker contract that drivers (Kafka, NATS, RabbitMQ...) implement,
// typed topics with a standard message envelope, and a consumer runtime with
// retries, a dead-letter topic, backpressure and graceful drain.
//
// Delivery is at-least-once: a message may be delivered again after a crash or
// a lost connection, so handlers must be idempotent (see the outbox module's
// Inbox for database-backed deduplication).
//
// An in-memory broker ships with the module for tests and local development.
// Any driver can be checked against the shared conformance suite in
// messagingtest.
package messaging

import (
	"context"
	"errors"
)

// Message is one message on a topic.
type Message struct {
	Topic   string
	Key     string // messages with the same key are delivered in order
	Headers map[string]string
	Body    []byte

	// Set by the broker on delivery.
	Partition int
	Offset    int64
}

// Delivery is a message handed to a subscriber. The handler must call exactly
// one of Ack or Nack.
type Delivery struct {
	Message Message
	// Attempt is how many times the broker has delivered this message to the
	// group (1 on the first delivery). Brokers that do not count deliveries
	// (Kafka) report 1 for the first delivery a process sees and raise it only
	// for redeliveries within that process.
	Attempt int

	ack  func() error
	nack func() error
}

// NewDelivery is for broker implementations: it builds a Delivery whose Ack and
// Nack call the given functions.
func NewDelivery(m Message, attempt int, ack, nack func() error) Delivery {
	return Delivery{Message: m, Attempt: attempt, ack: ack, nack: nack}
}

// Ack records the message as processed: it will not be delivered to this group
// again.
func (d Delivery) Ack() error {
	if d.ack == nil {
		return nil
	}
	return d.ack()
}

// Nack gives the message back for redelivery. Use it when processing was
// interrupted (shutdown) rather than failed.
func (d Delivery) Nack() error {
	if d.nack == nil {
		return nil
	}
	return d.nack()
}

// StartAt says where a brand-new consumer group begins reading.
type StartAt int

const (
	// Earliest starts at the oldest retained message.
	Earliest StartAt = iota
	// Latest starts after the newest message: only new messages are delivered.
	Latest
)

// SubscribeSpec describes a subscription.
type SubscribeSpec struct {
	Topic string
	// Group identifies the consumer group. Members of one group share the
	// messages (each message goes to one of them); different groups each
	// receive every message.
	Group string
	// StartAt applies when the group has no committed position yet.
	StartAt StartAt
	// MaxInFlight bounds messages delivered but not yet acknowledged. When it
	// is reached the broker stops delivering: this is the backpressure that
	// keeps a slow consumer from being flooded. 0 means 1.
	MaxInFlight int
}

// Handler receives deliveries. It may be called concurrently, but never
// concurrently for two messages of the same partition of the same group, and
// in order within a partition.
type Handler func(ctx context.Context, d Delivery)

// Subscription is a running subscription.
type Subscription interface {
	// Close stops new deliveries and waits for handlers still running (they are
	// expected to ack or nack). If ctx expires first, messages still unacked are
	// released for redelivery. After Close the subscription is finished.
	Close(ctx context.Context) error
}

// Publisher publishes messages.
type Publisher interface {
	// Publish appends the messages (each carries its Topic). It returns once the
	// broker has accepted them durably, according to the driver's guarantees.
	Publish(ctx context.Context, msgs ...Message) error
}

// Broker is the contract a messaging driver implements.
type Broker interface {
	Publisher
	Subscribe(ctx context.Context, spec SubscribeSpec, h Handler) (Subscription, error)
	// Close releases the broker's resources.
	Close(ctx context.Context) error
}

// Browser is implemented by brokers whose dead-letter topics are queues
// rather than logs (RabbitMQ): reading them through a new group would consume
// them, so the dead-letter tool lists them with Browse instead, which leaves
// them in place.
type Browser interface {
	// Browse returns up to limit messages of topic (a "<topic>.dlq") without
	// removing them.
	Browse(ctx context.Context, topic string, limit int) ([]Message, error)
}

// ErrClosed is returned by a broker that has been closed.
var ErrClosed = errors.New("messaging: broker closed")
