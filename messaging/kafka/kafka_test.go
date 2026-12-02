package kafka

import (
	"context"
	"errors"
	"github.com/Octophyn/graft/config"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"

	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
)

// startCluster runs franz-go's in-process fake Kafka cluster: it speaks the real
// Kafka wire protocol, including consumer groups and offset commits.
func startCluster(t *testing.T, partitions int) *kfake.Cluster {
	t.Helper()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.DefaultNumPartitions(partitions), kfake.AllowAutoTopicCreation(),
		kfake.GroupMinSessionTimeout(500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func newBroker(t *testing.T, c *kfake.Cluster, mod func(*Options)) *Broker {
	t.Helper()
	o := Options{Brokers: c.ListenAddrs(), Partitions: 4, AckInterval: 100 * time.Millisecond, SessionTimeout: 2 * time.Second}
	if mod != nil {
		mod(&o)
	}
	b, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = b.Close(ctx)
	})
	return b
}

// The Kafka driver is held to the same contract as every other driver. Kafka
// does not count deliveries, which is the one allowance.
func TestKafkaBrokerConforms(t *testing.T) {
	c := startCluster(t, 4)
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return newBroker(t, c, nil) }, messagingtest.NoDeliveryCount())
}

func TestHeadersAndKeyRoundTrip(t *testing.T) {
	c := startCluster(t, 4)
	b := newBroker(t, c, nil)
	topic := messagingtest.Topic(t)
	got := make(chan messaging.Message, 1)
	sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
		func(_ context.Context, d messaging.Delivery) { got <- d.Message; _ = d.Ack() })
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	err = b.Publish(context.Background(), messaging.Message{Topic: topic, Key: "order-7", Body: []byte("body"),
		Headers: map[string]string{"graft-message-id": "id-1", "traceparent": "00-aaa-bbb-01"}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m.Key != "order-7" || string(m.Body) != "body" || m.Headers["graft-message-id"] != "id-1" || m.Headers["traceparent"] != "00-aaa-bbb-01" {
			t.Fatalf("%+v", m)
		}
		if m.Offset != 0 || m.Partition < 0 || m.Partition > 3 {
			t.Fatalf("partition and offset come from Kafka: %+v", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery")
	}
}

// Two members of a group share a topic's partitions: Kafka's own assignment
// means no partition is processed by both, and every message is processed once.
func TestGroupMembersShareAndNeverOverlapOnAPartition(t *testing.T) {
	c := startCluster(t, 4)
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	active := map[int]int{}
	seen := map[string]int{}
	var violated atomic.Bool
	var done atomic.Int32
	handler := func(_ context.Context, d messaging.Delivery) {
		p := d.Message.Partition
		mu.Lock()
		active[p]++
		if active[p] > 1 {
			violated.Store(true)
		}
		seen[string(d.Message.Body)]++
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		active[p]--
		mu.Unlock()
		_ = d.Ack()
		done.Add(1)
	}
	var subs []messaging.Subscription
	for range 2 {
		b := newBroker(t, c, nil)
		s, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "workers", MaxInFlight: 4}, handler)
		if err != nil {
			t.Fatal(err)
		}
		subs = append(subs, s)
	}
	defer func() {
		for _, s := range subs {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = s.Close(ctx)
			cancel()
		}
	}()
	time.Sleep(2 * time.Second) // let the group settle on an assignment
	pub := newBroker(t, c, nil)
	for i := range 60 {
		if err := pub.Publish(context.Background(), messaging.Message{Topic: topic, Key: strconv.Itoa(i % 8), Body: []byte(strconv.Itoa(i))}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	for done.Load() < 60 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 60 {
		t.Fatalf("every message must be processed: saw %d of 60 (processed %d)", len(seen), done.Load())
	}
	if violated.Load() {
		t.Fatal("a partition was processed by two handlers at once")
	}
}

// When a member leaves, its partitions move to the survivor, which continues from
// the committed position: acknowledged work is not repeated, unfinished work is.
func TestFailoverContinuesFromTheCommittedOffset(t *testing.T) {
	c := startCluster(t, 2)
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	var processed []string
	record := func(_ context.Context, d messaging.Delivery) {
		mu.Lock()
		processed = append(processed, string(d.Message.Body))
		mu.Unlock()
		_ = d.Ack()
	}
	pub := newBroker(t, c, nil)
	a := newBroker(t, c, nil)
	subA, _ := a.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 2}, record)
	for i := range 10 {
		_ = pub.Publish(context.Background(), messaging.Message{Topic: topic, Key: strconv.Itoa(i), Body: []byte("first-" + strconv.Itoa(i))})
	}
	waitFor(t, "member A to process the first batch", func() bool { mu.Lock(); defer mu.Unlock(); return len(processed) == 10 })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = subA.Close(ctx) // A leaves: commits what it acknowledged
	cancel()

	b := newBroker(t, c, nil)
	subB, _ := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 2}, record)
	defer subB.Close(context.Background())
	for i := range 5 {
		_ = pub.Publish(context.Background(), messaging.Message{Topic: topic, Key: strconv.Itoa(i), Body: []byte("second-" + strconv.Itoa(i))})
	}
	waitFor(t, "member B to process the new messages", func() bool { mu.Lock(); defer mu.Unlock(); return len(processed) >= 15 })
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	counts := map[string]int{}
	for _, p := range processed {
		counts[p]++
	}
	for p, n := range counts {
		if n != 1 {
			t.Fatalf("%s processed %d times: a member that left cleanly committed its work, so the survivor must not repeat it", p, n)
		}
	}
	if len(counts) != 15 {
		t.Fatalf("%d distinct messages, want 15", len(counts))
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTopicsAreCreatedWithTheConfiguredPartitionCount(t *testing.T) {
	c := startCluster(t, 1) // the cluster default is 1; the driver asks for 6
	b := newBroker(t, c, func(o *Options) { o.Partitions = 6 })
	topic := messagingtest.Topic(t)
	if err := b.Publish(context.Background(), messaging.Message{Topic: topic, Key: "a", Body: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	var mu sync.Mutex
	sub, _ := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 8},
		func(_ context.Context, d messaging.Delivery) {
			mu.Lock()
			seen[d.Message.Partition] = true
			mu.Unlock()
			_ = d.Ack()
		})
	defer sub.Close(context.Background())
	for i := range 120 {
		_ = b.Publish(context.Background(), messaging.Message{Topic: topic, Key: strconv.Itoa(i), Body: []byte("x")})
	}
	waitFor(t, "spread over partitions", func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) >= 4 })
}

func TestHealthCheckAndOptions(t *testing.T) {
	c := startCluster(t, 1)
	b := newBroker(t, c, nil)
	if err := b.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{}); err == nil {
		t.Fatal("brokers are required")
	}
}

func TestConfiguredBroker(t *testing.T) {
	c := startCluster(t, 1)
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{"kafka": map[string]any{
		"brokers": c.ListenAddrs(), "partitions": 3, "session_timeout": "2s", "ack_interval": "100ms"}}})
	b, err := FromConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	if b.(*Broker).o.Partitions != 3 {
		t.Fatal("settings come from the messaging.kafka section")
	}
	got := make(chan string, 1)
	topic := messagingtest.Topic(t)
	sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: "g", MaxInFlight: 1},
		func(_ context.Context, d messaging.Delivery) { got <- string(d.Message.Body); _ = d.Ack() })
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	_ = b.Publish(context.Background(), messaging.Message{Topic: topic, Body: []byte("configured")})
	select {
	case v := <-got:
		if v != "configured" {
			t.Fatal(v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery")
	}
	if _, err := FromConfig(config.FromMap(map[string]any{}), nil); err == nil {
		t.Fatal("messaging.kafka.brokers is required")
	}
}

// Publish returns the context's error when it ends first, and publishing
// nothing is a no-op. (The hang this guards against needs a broker that was
// connected and then died: integration's TestKafkaRestartUnderLiveClients.)
func TestPublishHonoursTheContextWhenBrokersAreDown(t *testing.T) {
	b, err := New(Options{Brokers: []string{"127.0.0.1:1"}, DisableTopicCreation: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	if err := b.Publish(context.Background()); err != nil {
		t.Fatalf("publishing nothing: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = b.Publish(ctx, messaging.Message{Topic: "t", Body: []byte("x")})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the context's error, got %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Publish returned after %v, long after its 500ms deadline", d)
	}
}
