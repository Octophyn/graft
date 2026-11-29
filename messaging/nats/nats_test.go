package nats

import (
	"context"
	"github.com/Octophyn/graft/config"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
)

// startServer runs a real JetStream server inside the test process.
func startServer(t *testing.T) *natsserver.Server {
	t.Helper()
	s, err := natsserver.NewServer(&natsserver.Options{
		Port: -1, JetStream: true, StoreDir: t.TempDir(), NoSigs: true, NoLog: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(15 * time.Second) {
		t.Fatal("NATS server did not start")
	}
	t.Cleanup(func() { s.Shutdown(); s.WaitForShutdown() })
	return s
}

func newBroker(t *testing.T, s *natsserver.Server, mod func(*Options)) *Broker {
	t.Helper()
	o := Options{URL: s.ClientURL(), Partitions: 4, AckWait: 5 * time.Second, Memory: true}
	if mod != nil {
		mod(&o)
	}
	b, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	return b
}

// The NATS driver is held to exactly the contract every driver must meet, against
// a real JetStream server.
func TestNATSBrokerConforms(t *testing.T) {
	s := startServer(t)
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return newBroker(t, s, nil) })
}

func TestHeadersKeepTheirCaseAndServerHeadersStayHidden(t *testing.T) {
	s := startServer(t)
	b := newBroker(t, s, nil)
	got := make(chan messaging.Message, 1)
	topic := messagingtest.Topic(t)
	sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
		func(_ context.Context, d messaging.Delivery) { got <- d.Message; _ = d.Ack() })
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	err = b.Publish(context.Background(), messaging.Message{Topic: topic, Key: "k", Body: []byte("x"),
		Headers: map[string]string{"graft-message-id": "id-1", "traceparent": "00-aaa-bbb-01", "MixedCase": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m.Headers["graft-message-id"] != "id-1" || m.Headers["traceparent"] != "00-aaa-bbb-01" || m.Headers["MixedCase"] != "v" {
			t.Fatalf("header names must survive exactly (trace context depends on it): %v", m.Headers)
		}
		for k := range m.Headers {
			if len(k) >= 5 && k[:5] == "Nats-" || k == keyHeader {
				t.Fatalf("transport bookkeeping must not leak into application headers: %v", m.Headers)
			}
		}
		if m.Key != "k" {
			t.Fatalf("%q", m.Key)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no delivery")
	}
}

func TestRepublishWithTheSameIDIsStoredOnce(t *testing.T) {
	s := startServer(t)
	b := newBroker(t, s, nil)
	topic := messagingtest.Topic(t)
	var n atomic.Int32
	sub, _ := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 4},
		func(_ context.Context, d messaging.Delivery) { n.Add(1); _ = d.Ack() })
	defer sub.Close(context.Background())
	msg := messaging.Message{Topic: topic, Key: "k", Body: []byte("once"), Headers: map[string]string{messaging.HeaderID: "evt-1"}}
	for range 3 { // an outbox relay re-sending after a crash
		if err := b.Publish(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if n.Load() != 1 {
		t.Fatalf("JetStream de-duplicates on the message id within its window: delivered %d times", n.Load())
	}
}

// Two separate processes (connections) in one group must still never run two
// messages of one partition at the same time: the server enforces it.
func TestPartitionsAreSerialAcrossGroupMembers(t *testing.T) {
	s := startServer(t)
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	active := map[string]int{}
	var violated atomic.Bool
	var done atomic.Int32
	handler := func(_ context.Context, d messaging.Delivery) {
		k := d.Message.Key
		mu.Lock()
		active[k]++
		if active[k] > 1 {
			violated.Store(true)
		}
		mu.Unlock()
		time.Sleep(3 * time.Millisecond)
		mu.Lock()
		active[k]--
		mu.Unlock()
		_ = d.Ack()
		done.Add(1)
	}
	for range 2 { // two members, each with its own connection
		b := newBroker(t, s, nil)
		sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "workers", MaxInFlight: 8}, handler)
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close(context.Background())
	}
	pub := newBroker(t, s, nil)
	for i := range 60 {
		_ = pub.Publish(context.Background(), messaging.Message{Topic: topic, Key: string(rune('a' + i%3)), Body: []byte{byte(i)}})
	}
	deadline := time.Now().Add(15 * time.Second)
	for done.Load() < 60 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if done.Load() != 60 {
		t.Fatalf("processed %d of 60", done.Load())
	}
	if violated.Load() {
		t.Fatal("two members processed messages of the same key concurrently: ordering would be lost")
	}
}

// A process that dies mid-message (connection lost, no nack) must not strand the
// message: the server redelivers it to the group after AckWait.
func TestCrashedMembersMessageIsRedeliveredAfterAckWait(t *testing.T) {
	s := startServer(t)
	topic := messagingtest.Topic(t)
	short := func(o *Options) { o.AckWait = 600 * time.Millisecond }

	crashing := newBroker(t, s, short)
	held := make(chan struct{}, 1)
	_, err := crashing.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
		func(_ context.Context, d messaging.Delivery) {
			held <- struct{}{}
			select {} // the process is gone; never acks
		})
	if err != nil {
		t.Fatal(err)
	}
	pub := newBroker(t, s, nil)
	_ = pub.Publish(context.Background(), messaging.Message{Topic: topic, Key: "k", Body: []byte("precious")})
	<-held
	crashing.nc.Close() // kill the connection abruptly, without releasing anything

	survivor := newBroker(t, s, short)
	got := make(chan int, 1)
	sub, _ := survivor.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
		func(_ context.Context, d messaging.Delivery) { got <- d.Attempt; _ = d.Ack() })
	defer sub.Close(context.Background())
	select {
	case attempt := <-got:
		if attempt < 2 {
			t.Fatalf("it is a redelivery: attempt %d", attempt)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the message was stranded by the crashed member")
	}
}

// A handler that runs longer than AckWait must not have its message redelivered
// to someone else while it is still working.
func TestSlowHandlersAreKeptAlive(t *testing.T) {
	s := startServer(t)
	b := newBroker(t, s, func(o *Options) { o.AckWait = 600 * time.Millisecond })
	topic := messagingtest.Topic(t)
	var runs atomic.Int32
	sub, _ := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 2},
		func(_ context.Context, d messaging.Delivery) {
			runs.Add(1)
			time.Sleep(2 * time.Second) // more than three times AckWait
			_ = d.Ack()
		})
	defer sub.Close(context.Background())
	_ = b.Publish(context.Background(), messaging.Message{Topic: topic, Body: []byte("slow")})
	time.Sleep(3 * time.Second)
	if runs.Load() != 1 {
		t.Fatalf("heartbeats must keep a long-running message from being redelivered: ran %d times", runs.Load())
	}
}

func TestTopicNamesAreSanitisedAndStreamsDoNotCollide(t *testing.T) {
	if streamName("a.b") == streamName("a_b") {
		t.Fatal("distinct topics must never share a stream")
	}
	if subjectToken("orders created*>") != "orders_created__" {
		t.Fatalf("%q", subjectToken("orders created*>"))
	}
	s := startServer(t)
	b := newBroker(t, s, nil)
	got := make(chan string, 4)
	for _, topic := range []string{"orders.created", "orders.created.dlq", "weird topic*"} {
		topic := topic
		sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
			func(_ context.Context, d messaging.Delivery) {
				got <- topic + ":" + string(d.Message.Body)
				_ = d.Ack()
			})
		if err != nil {
			t.Fatalf("%q: %v", topic, err)
		}
		defer sub.Close(context.Background())
		if err := b.Publish(context.Background(), messaging.Message{Topic: topic, Body: []byte("x")}); err != nil {
			t.Fatalf("%q: %v", topic, err)
		}
	}
	seen := map[string]bool{}
	for range 3 {
		select {
		case v := <-got:
			seen[v] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("only saw %v", seen)
		}
	}
	for _, want := range []string{"orders.created:x", "orders.created.dlq:x", "weird topic*:x"} {
		if !seen[want] {
			t.Errorf("%q was not delivered to its own topic: %v", want, seen)
		}
	}
}

func TestHealthCheck(t *testing.T) {
	s := startServer(t)
	b := newBroker(t, s, nil)
	if err := b.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	s.WaitForShutdown()
	time.Sleep(300 * time.Millisecond)
	if err := b.HealthCheck(context.Background()); err == nil {
		t.Fatal("readiness must report a lost broker")
	}
}

func TestOptionsValidation(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("a URL is required")
	}
	if _, err := New(Options{URL: "nats://127.0.0.1:1"}); err == nil {
		t.Fatal("an unreachable server is a startup error")
	}
}

func TestConfiguredBroker(t *testing.T) {
	s := startServer(t)
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{"nats": map[string]any{
		"url": s.ClientURL(), "partitions": 2, "memory": true, "ack_wait": "5s"}}})
	b, err := FromConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	if b.(*Broker).o.Partitions != 2 {
		t.Fatal("settings come from the messaging.nats section")
	}
	got := make(chan string, 1)
	topic := messagingtest.Topic(t)
	sub, _ := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
		func(_ context.Context, d messaging.Delivery) { got <- string(d.Message.Body); _ = d.Ack() })
	defer sub.Close(context.Background())
	_ = b.Publish(context.Background(), messaging.Message{Topic: topic, Body: []byte("configured")})
	select {
	case v := <-got:
		if v != "configured" {
			t.Fatal(v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no delivery")
	}
	if _, err := FromConfig(config.FromMap(map[string]any{}), nil); err == nil {
		t.Fatal("messaging.nats.url is required")
	}
}
