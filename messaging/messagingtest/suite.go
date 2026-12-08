// Package messagingtest is the conformance suite for messaging.Broker
// implementations. A driver (Kafka, NATS, RabbitMQ...) is correct for Graft when
// Run passes against it:
//
//	func TestKafkaBroker(t *testing.T) {
//	    messagingtest.Run(t, func(t *testing.T) messaging.Broker { return newTestKafka(t) })
//	}
//
// Each test gets a fresh broker (or at least fresh topic names, via Topic).
package messagingtest

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/messaging"
)

// Factory returns a ready broker for one test; clean-up goes through t.Cleanup.
type Factory func(t *testing.T) messaging.Broker

// Option relaxes the suite for brokers that cannot meet an optional part of the
// contract.
type Option func(*config)

type config struct{ deliveryCount, retention bool }

// NoDeliveryCount is for brokers that do not count deliveries (Kafka): the
// suite then does not require Delivery.Attempt to grow across redeliveries to
// different subscribers.
func NoDeliveryCount() Option { return func(c *config) { c.deliveryCount = false } }

// NoRetention is for brokers that keep messages only for groups that already
// exist (RabbitMQ's queues, unlike a log): a group subscribing for the first
// time receives only messages published after it subscribed, whatever its
// StartAt. The suite then checks exactly that instead of StartAt.
func NoRetention() Option { return func(c *config) { c.retention = false } }

var (
	topicSeq atomic.Int64
	runID    = time.Now().UnixNano() % 1e9
	badChars = regexp.MustCompile(`[^a-zA-Z0-9._-]`)
)

// Topic returns a topic name unique to this test run, so tests do not see each
// other's messages on a shared broker, even one that outlives the run (a real
// Kafka). It uses only letters, digits, '.', '_' and '-', which every broker
// accepts (Kafka rejects '/' and spaces in topic names).
func Topic(t *testing.T) string {
	return fmt.Sprintf("conf-%s-%d-%d", badChars.ReplaceAllString(t.Name(), "_"), runID, topicSeq.Add(1))
}

const wait = 10 * time.Second

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// collector is a handler that acknowledges everything and records it.
type collector struct {
	mu   sync.Mutex
	msgs []messaging.Message
	atts []int
}

func (c *collector) handle(_ context.Context, d messaging.Delivery) {
	c.mu.Lock()
	c.msgs = append(c.msgs, d.Message)
	c.atts = append(c.atts, d.Attempt)
	c.mu.Unlock()
	_ = d.Ack()
}

func (c *collector) count() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.msgs) }
func (c *collector) bodies() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.msgs))
	for i, m := range c.msgs {
		out[i] = string(m.Body)
	}
	return out
}

func publish(t *testing.T, b messaging.Broker, topic, key string, bodies ...string) {
	t.Helper()
	for _, body := range bodies {
		if err := b.Publish(context.Background(), messaging.Message{Topic: topic, Key: key, Body: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
}

func subscribe(t *testing.T, b messaging.Broker, topic, group string, inFlight int, startAt messaging.StartAt, h messaging.Handler) messaging.Subscription {
	t.Helper()
	sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: group, MaxInFlight: inFlight, StartAt: startAt}, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sub.Close(ctx)
	})
	return sub
}

func closeSub(t *testing.T, s messaging.Subscription) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.Close(ctx)
}

// Run executes the whole suite.
func Run(t *testing.T, newBroker Factory, opts ...Option) {
	cfg := &config{deliveryCount: true, retention: true}
	for _, o := range opts {
		o(cfg)
	}
	tests := map[string]func(*testing.T, messaging.Broker){
		"RoundTripPreservesKeyHeadersAndBody": roundTrip,
		"GroupsEachReceiveEveryMessage":       groupsFanOut,
		"MembersOfAGroupShareMessages":        competingConsumers,
		"SameKeyIsDeliveredInOrder":           orderingPerKey,
		"SameKeyIsNeverProcessedConcurrently": noConcurrencyPerKey,
		"UnackedMessagesAreRedelivered":       func(t *testing.T, b messaging.Broker) { unackedRedelivered(t, b, cfg.deliveryCount) },
		"NackRedelivers":                      nackRedelivers,
		"AckedMessagesStayAcked":              ackedStayAcked,
		"MaxInFlightIsRespected":              maxInFlight,
		"NewGroupStartPosition":               func(t *testing.T, b messaging.Broker) { startPosition(t, b, cfg.retention) },
		"ClosedSubscriptionReceivesNothing":   closedReceivesNothing,
		"ConcurrentPublishersLoseNothing":     concurrentPublishers,
		"PublishValidatesTopic":               publishValidates,
	}
	for name, fn := range tests {
		t.Run(name, func(t *testing.T) { fn(t, newBroker(t)) })
	}
}

func roundTrip(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	c := &collector{}
	subscribe(t, b, topic, "g", 4, messaging.Earliest, c.handle)
	msg := messaging.Message{Topic: topic, Key: "order-7", Headers: map[string]string{"a": "1", "b": "two"}, Body: []byte("payload")}
	if err := b.Publish(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the message", func() bool { return c.count() == 1 })
	got := c.msgs[0]
	if got.Topic != topic || got.Key != "order-7" || string(got.Body) != "payload" || got.Headers["a"] != "1" || got.Headers["b"] != "two" {
		t.Fatalf("%+v", got)
	}
	msg.Headers["a"] = "mutated"
	msg.Body[0] = 'X'
	if c.msgs[0].Headers["a"] != "1" || string(c.msgs[0].Body) != "payload" {
		t.Fatal("the broker must not alias the publisher's buffers")
	}
}

func groupsFanOut(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	a, c := &collector{}, &collector{}
	subscribe(t, b, topic, "billing", 4, messaging.Earliest, a.handle)
	subscribe(t, b, topic, "search", 4, messaging.Earliest, c.handle)
	publish(t, b, topic, "", "1", "2", "3")
	eventually(t, "both groups to see all 3", func() bool { return a.count() == 3 && c.count() == 3 })
}

func competingConsumers(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	a, c := &collector{}, &collector{}
	subscribe(t, b, topic, "workers", 4, messaging.Earliest, a.handle)
	subscribe(t, b, topic, "workers", 4, messaging.Earliest, c.handle)
	const n = 60
	for i := range n {
		publish(t, b, topic, strconv.Itoa(i), strconv.Itoa(i))
	}
	eventually(t, "all messages", func() bool { return a.count()+c.count() == n })
	time.Sleep(50 * time.Millisecond)
	if a.count()+c.count() != n {
		t.Fatalf("a message must go to exactly one member of the group: %d + %d != %d", a.count(), c.count(), n)
	}
	seen := map[string]bool{}
	for _, body := range append(a.bodies(), c.bodies()...) {
		if seen[body] {
			t.Fatalf("message %s delivered to two members of one group", body)
		}
		seen[body] = true
	}
}

func orderingPerKey(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	c := &collector{}
	subscribe(t, b, topic, "g", 8, messaging.Earliest, c.handle)
	var want []string
	for i := range 100 {
		want = append(want, strconv.Itoa(i))
	}
	publish(t, b, topic, "same-key", want...)
	eventually(t, "100 messages", func() bool { return c.count() == 100 })
	for i, got := range c.bodies() {
		if got != want[i] {
			t.Fatalf("message %d out of order: got %s", i, got)
		}
	}
}

func noConcurrencyPerKey(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	var mu sync.Mutex
	active := map[string]int{}
	var violated atomic.Bool
	var done atomic.Int32
	subscribe(t, b, topic, "g", 16, messaging.Earliest, func(_ context.Context, d messaging.Delivery) {
		k := d.Message.Key
		mu.Lock()
		active[k]++
		if active[k] > 1 {
			violated.Store(true)
		}
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		active[k]--
		mu.Unlock()
		_ = d.Ack()
		done.Add(1)
	})
	for i := range 80 {
		publish(t, b, topic, strconv.Itoa(i%4), strconv.Itoa(i))
	}
	eventually(t, "80 messages", func() bool { return done.Load() == 80 })
	if violated.Load() {
		t.Fatal("two messages with the same key were processed at the same time: ordering would be lost")
	}
}

func unackedRedelivered(t *testing.T, b messaging.Broker, countsDeliveries bool) {
	topic := Topic(t)
	got := make(chan struct{}, 1)
	s1 := subscribe(t, b, topic, "g", 1, messaging.Earliest, func(_ context.Context, d messaging.Delivery) {
		got <- struct{}{} // never acked: the consumer "crashed"
	})
	publish(t, b, topic, "k", "important")
	<-got
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = s1.Close(short) // times out: the handler never finished

	c := &collector{}
	subscribe(t, b, topic, "g", 1, messaging.Earliest, c.handle)
	eventually(t, "redelivery to the group's next subscriber", func() bool { return c.count() == 1 })
	if string(c.msgs[0].Body) != "important" {
		t.Fatalf("%+v", c.msgs[0])
	}
	if countsDeliveries && c.atts[0] < 2 {
		t.Fatalf("a redelivered message reports its delivery count: attempts=%v", c.atts)
	}
}

func nackRedelivers(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	var attempts []int
	var mu sync.Mutex
	done := make(chan struct{})
	subscribe(t, b, topic, "g", 1, messaging.Earliest, func(_ context.Context, d messaging.Delivery) {
		mu.Lock()
		attempts = append(attempts, d.Attempt)
		n := len(attempts)
		mu.Unlock()
		if n < 3 {
			_ = d.Nack()
			return
		}
		_ = d.Ack()
		close(done)
	})
	publish(t, b, topic, "", "retry-me")
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("timed out")
	}
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(attempts) != "[1 2 3]" {
		t.Fatalf("each redelivery increments the attempt: %v", attempts)
	}
}

func ackedStayAcked(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	c := &collector{}
	s1 := subscribe(t, b, topic, "g", 2, messaging.Earliest, c.handle)
	publish(t, b, topic, "", "a", "b", "c")
	eventually(t, "three messages", func() bool { return c.count() == 3 })
	closeSub(t, s1)
	c2 := &collector{}
	subscribe(t, b, topic, "g", 2, messaging.Earliest, c2.handle)
	publish(t, b, topic, "", "d")
	eventually(t, "the new message", func() bool { return c2.count() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if got := c2.bodies(); len(got) != 1 || got[0] != "d" {
		t.Fatalf("a group resumes after its last acknowledged message; got %v", got)
	}
}

func maxInFlight(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	const limit = 3
	var cur, peak atomic.Int32
	release := make(chan struct{})
	var done atomic.Int32
	subscribe(t, b, topic, "g", limit, messaging.Earliest, func(_ context.Context, d messaging.Delivery) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		cur.Add(-1)
		_ = d.Ack()
		done.Add(1)
	})
	for i := range 30 { // distinct keys so partitions do not serialise them
		publish(t, b, topic, strconv.Itoa(i), strconv.Itoa(i))
	}
	eventually(t, "the in-flight limit to fill", func() bool { return cur.Load() >= 1 })
	time.Sleep(150 * time.Millisecond) // give an unbounded broker the chance to overshoot
	if p := peak.Load(); p > limit {
		t.Fatalf("MaxInFlight=%d but %d messages were in flight: a slow consumer must not be flooded", limit, p)
	}
	close(release)
	eventually(t, "all 30", func() bool { return done.Load() == 30 })
	if p := peak.Load(); p > limit {
		t.Fatalf("peak %d exceeds %d", p, limit)
	}
}

func startPosition(t *testing.T, b messaging.Broker, retention bool) {
	topic := Topic(t)
	publish(t, b, topic, "", "old-1", "old-2")
	early, late := &collector{}, &collector{}
	subscribe(t, b, topic, "from-start", 2, messaging.Earliest, early.handle)
	subscribe(t, b, topic, "from-now", 2, messaging.Latest, late.handle)
	publish(t, b, topic, "", "new")
	if !retention {
		eventually(t, "both groups to see the new message", func() bool { return early.count() == 1 && late.count() == 1 })
		time.Sleep(100 * time.Millisecond)
		if early.count() != 1 || early.bodies()[0] != "new" {
			t.Fatalf("without retention a new group sees only newer messages, got %v", early.bodies())
		}
		return
	}
	eventually(t, "earliest group", func() bool { return early.count() == 3 })
	eventually(t, "latest group", func() bool { return late.count() == 1 })
	if got := late.bodies(); got[0] != "new" {
		t.Fatalf("a group started at Latest sees only newer messages, got %v", got)
	}
}

func closedReceivesNothing(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	c := &collector{}
	s := subscribe(t, b, topic, "g", 2, messaging.Earliest, c.handle)
	publish(t, b, topic, "", "before")
	eventually(t, "the first message", func() bool { return c.count() == 1 })
	closeSub(t, s)
	publish(t, b, topic, "", "after")
	time.Sleep(100 * time.Millisecond)
	if c.count() != 1 {
		t.Fatalf("a closed subscription must not receive: %v", c.bodies())
	}
}

func concurrentPublishers(t *testing.T, b messaging.Broker) {
	topic := Topic(t)
	c := &collector{}
	subscribe(t, b, topic, "g", 8, messaging.Earliest, c.handle)
	var wg sync.WaitGroup
	for p := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				publish(t, b, topic, strconv.Itoa(i%5), fmt.Sprintf("%d-%d", p, i))
			}
		}()
	}
	wg.Wait()
	eventually(t, "400 messages", func() bool { return c.count() == 400 })
	seen := map[string]bool{}
	for _, body := range c.bodies() {
		seen[body] = true
	}
	if len(seen) != 400 {
		t.Fatalf("expected 400 distinct messages, got %d", len(seen))
	}
}

func publishValidates(t *testing.T, b messaging.Broker) {
	if err := b.Publish(context.Background(), messaging.Message{Body: []byte("x")}); err == nil {
		t.Fatal("a message without a topic must be rejected")
	}
	if _, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: "t"}, func(context.Context, messaging.Delivery) {}); err == nil {
		t.Fatal("a subscription without a group must be rejected")
	}
}
