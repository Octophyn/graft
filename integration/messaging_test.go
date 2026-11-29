package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/kafka"
	"github.com/Octophyn/graft/messaging/messagingtest"
	gnats "github.com/Octophyn/graft/messaging/nats"
	"github.com/Octophyn/graft/outbox"
)

func kafkaBroker(t *testing.T) *kafka.Broker {
	t.Helper()
	b, err := kafka.New(kafka.Options{Brokers: strings.Split(need(t, "GRAFT_IT_KAFKA_BROKERS"), ","), Partitions: 4,
		AckInterval: 100 * time.Millisecond, SessionTimeout: 6 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = b.Close(ctx)
	})
	return b
}

// The same conformance suite the in-memory broker passes, against a real Kafka.
func TestKafkaConformsOnRealBroker(t *testing.T) {
	need(t, "GRAFT_IT_KAFKA_BROKERS")
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return kafkaBroker(t) }, messagingtest.NoDeliveryCount())
}

// ... and against a real NATS JetStream server.
func TestNATSConformsOnRealServer(t *testing.T) {
	url := need(t, "GRAFT_IT_NATS_URL")
	messagingtest.Run(t, func(t *testing.T) messaging.Broker {
		b, err := gnats.New(gnats.Options{URL: url, Partitions: 4, AckWait: 2 * time.Second, Memory: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = b.Close(ctx)
		})
		return b
	})
}

func TestKafkaHealthAndUnreachable(t *testing.T) {
	b := kafkaBroker(t)
	if err := b.HealthCheck(context.Background()); err != nil {
		t.Fatalf("health against a live broker: %v", err)
	}
	bad, err := kafka.New(kafka.Options{Brokers: []string{"127.0.0.1:1"}})
	if err == nil {
		defer bad.Close(context.Background())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if bad.HealthCheck(ctx) == nil {
			t.Fatal("an unreachable broker must fail its health check")
		}
	}
}

type orderCreated struct {
	ID int `json:"id"`
}

// HTTP-style write -> Postgres row + outbox row in one transaction -> relay ->
// real Kafka -> consumer with inbox de-duplication. Then Kafka is stopped while
// writes continue: nothing is lost, and everything arrives once it is back.
func TestOutboxPostgresToKafkaSurvivesBrokerOutage(t *testing.T) {
	e := engines[0]
	dsn := e.isolated(t, need(t, e.env))
	d := e.open(t, dsn, db.MigrationSet{})
	ctx := context.Background()
	if _, err := d.Exec(ctx, "CREATE TABLE orders (id BIGINT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	cfg := outbox.Config{Relay: true, PollInterval: 50 * time.Millisecond, BatchSize: 100, LeaseTTL: 2 * time.Second,
		Retention: time.Hour, InboxRetention: time.Hour, RequireTransaction: true, AutoMigrate: true, Broker: "default",
		MaxAttempts: 2} // low on purpose: an outage charged to the messages would park them within seconds
	o, err := outbox.New(d, cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Start(ctx); err != nil {
		t.Fatal(err)
	}
	broker := kafkaBroker(t)
	topic := messaging.NewTopic[orderCreated](fmt.Sprintf("it.orders.%d", time.Now().UnixNano()))

	var mu sync.Mutex
	seen := map[int]int{}
	sub, err := broker.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic.Name(), Group: "it-consumer", MaxInFlight: 16, StartAt: messaging.Earliest},
		func(_ context.Context, dl messaging.Delivery) {
			var v orderCreated
			if err := json.Unmarshal(dl.Message.Body, &v); err != nil {
				_ = dl.Nack()
				return
			}
			mu.Lock()
			seen[v.ID]++
			mu.Unlock()
			_ = dl.Ack()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(ctx)

	relay := outbox.NewRelay(o, cfg, broker, quiet)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = relay.Run(rctx); close(done) }()
	defer func() { cancel(); <-done }()

	save := func(id int) error {
		return d.Tx(ctx, func(ctx context.Context) error {
			if _, err := d.Exec(ctx, "INSERT INTO orders (id) VALUES ($1)", id); err != nil {
				return err
			}
			return outbox.Publish(ctx, o, topic, orderCreated{ID: id})
		})
	}
	got := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }

	for i := 1; i <= 50; i++ {
		if err := save(i); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "first 50 events reach the consumer through Kafka", 60*time.Second, func() bool { return got() == 50 })

	if _, err := exec.LookPath("podman"); err == nil && exec.Command("podman", "inspect", "graft-it-kafka").Run() == nil {
		if out, err := exec.Command("podman", "stop", "-t", "0", "graft-it-kafka").CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		restarted := false
		t.Cleanup(func() {
			if !restarted {
				_ = exec.Command("podman", "start", "graft-it-kafka").Run()
			}
		})
		// the business transaction must not depend on the broker being up
		start := time.Now()
		for i := 51; i <= 100; i++ {
			if err := save(i); err != nil {
				t.Fatalf("writes must keep committing while Kafka is down: %v", err)
			}
		}
		t.Logf("50 transactions committed in %v with Kafka down", time.Since(start))
		time.Sleep(2 * time.Second)
		if got() != 50 {
			t.Fatalf("nothing can be delivered while Kafka is down, got %d", got())
		}
		if err := exec.Command("podman", "start", "graft-it-kafka").Run(); err != nil {
			t.Fatal(err)
		}
		restarted = true
		eventually(t, "all 100 events delivered after Kafka returns", 120*time.Second, func() bool { return got() == 100 })
		if n, err := o.Parked(ctx); err != nil || n != 0 {
			t.Fatalf("a broker outage must never park messages: %d parked (%v)", n, err)
		}
	} else {
		for i := 51; i <= 100; i++ {
			_ = save(i)
		}
		eventually(t, "100 events", 60*time.Second, func() bool { return got() == 100 })
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i <= 100; i++ {
		if seen[i] < 1 {
			t.Fatalf("event %d lost", i)
		}
	}
	dup := 0
	for _, n := range seen {
		if n > 1 {
			dup++
		}
	}
	t.Logf("at-least-once: %d of 100 events were delivered more than once (the inbox de-duplicates these)", dup)
}

// Consumers join and leave one Kafka group while messages keep flowing: two
// members to start, a third joins, one leaves, then another is cut off
// without a graceful leave. Every message must be delivered (at-least-once:
// replays after a rebalance are allowed), and per key the first deliveries
// must come in publish order.
func TestKafkaRebalanceUnderLoad(t *testing.T) {
	b := kafkaBroker(t)
	topic := messagingtest.Topic(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const keys, perKey = 16, 400 // published over about 16 s

	var mu sync.Mutex
	next := map[string]int{} // per key: the next sequence number not yet seen
	var outOfOrder []string
	var handle messaging.Handler
	var deliveries, replays int
	byMember := map[string]int{}
	handler := func(member string) messaging.Handler {
		return func(ctx context.Context, d messaging.Delivery) {
			mu.Lock()
			byMember[member]++
			mu.Unlock()
			handle(ctx, d)
		}
	}
	handle = func(_ context.Context, d messaging.Delivery) {
		var seq int
		_, _ = fmt.Sscanf(string(d.Message.Body), "%d", &seq)
		mu.Lock()
		deliveries++
		switch k := d.Message.Key; {
		case seq < next[k]:
			replays++ // already seen: redelivered after a rebalance
		case seq == next[k]:
			next[k]++
		default:
			outOfOrder = append(outOfOrder, fmt.Sprintf("%s: got %d, expected %d", k, seq, next[k]))
			next[k] = seq + 1
		}
		mu.Unlock()
		time.Sleep(time.Millisecond) // a little work, so rebalances land mid-stream
		_ = d.Ack()
	}
	join := func(member string) messaging.Subscription {
		s, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "rebalance", StartAt: messaging.Earliest, MaxInFlight: 8}, handler(member))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	m1, m2 := join("m1"), join("m2")

	published := make(chan struct{})
	go func() {
		defer close(published)
		for i := range perKey {
			batch := make([]messaging.Message, 0, keys)
			for k := range keys {
				batch = append(batch, messaging.Message{Topic: topic, Key: fmt.Sprintf("key-%02d", k), Body: []byte(fmt.Sprint(i))})
			}
			if err := b.Publish(ctx, batch...); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(40 * time.Millisecond) // about 6 s of steady traffic
		}
	}()
	// Each step waits for the group to be consuming in the new shape, so the
	// rebalances happen under traffic however slowly the group forms.
	consuming := func(member string) {
		t.Helper()
		mu.Lock()
		from := byMember[member]
		mu.Unlock()
		eventually(t, member+" consuming", 30*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return byMember[member] >= from+20
		})
	}
	consuming("m1")
	consuming("m2")
	m3 := join("m3") // a member joins
	consuming("m3")
	if err := m1.Close(ctx); err != nil { // one leaves gracefully
		t.Fatal(err)
	}
	consuming("m3")
	cctx, ccancel := context.WithTimeout(ctx, time.Millisecond)
	_ = m2.Close(cctx) // another is cut off: its unacked messages are released
	ccancel()
	consuming("m3")
	<-published

	eventually(t, "every message delivered", 90*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for k := range keys {
			if next[fmt.Sprintf("key-%02d", k)] < perKey {
				return false
			}
		}
		return true
	})
	_ = m3.Close(context.Background())
	mu.Lock()
	defer mu.Unlock()
	for _, m := range []string{"m1", "m2", "m3"} {
		if byMember[m] == 0 {
			t.Fatalf("every member must take part, or no rebalance was tested: %v", byMember)
		}
	}
	if len(outOfOrder) > 0 {
		t.Fatalf("per-key order broken %d times, e.g. %v", len(outOfOrder), outOfOrder[:min(5, len(outOfOrder))])
	}
	t.Logf("%d messages, %d deliveries, %d replays after rebalances; by member %v", keys*perKey, deliveries, replays, byMember)
}
