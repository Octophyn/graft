package rabbitmq

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
)

// serverURL is a RabbitMQ 4 to test against (scripts/services.sh starts one);
// the tests that need it skip without GRAFT_IT_RABBITMQ_URL, and fail without
// it under GRAFT_IT_REQUIRED=1.
func serverURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("GRAFT_IT_RABBITMQ_URL")
	if u == "" {
		if os.Getenv("GRAFT_IT_REQUIRED") == "1" {
			t.Fatal("GRAFT_IT_RABBITMQ_URL is not set: start the services with scripts/services.sh up")
		}
		t.Skip("GRAFT_IT_RABBITMQ_URL not set: run scripts/services.sh up and eval \"$(scripts/services.sh env)\"")
	}
	return u
}

func newBroker(t *testing.T, mod func(*Options)) *Broker {
	t.Helper()
	o := Options{URL: serverURL(t), Partitions: 4}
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

// The driver meets the contract every driver must meet, on a real server,
// except retention for groups that do not exist yet (a queue, not a log).
func TestRabbitMQBrokerConforms(t *testing.T) {
	serverURL(t)
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return newBroker(t, nil) }, messagingtest.NoRetention())
}

func subscribeCollect(t *testing.T, b *Broker, topic, group string) (func() []messaging.Message, messaging.Subscription) {
	t.Helper()
	var mu sync.Mutex
	var got []messaging.Message
	sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic, Group: group, MaxInFlight: 4},
		func(_ context.Context, d messaging.Delivery) {
			mu.Lock()
			got = append(got, d.Message)
			mu.Unlock()
			_ = d.Ack()
		})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Close(context.Background()) })
	return func() []messaging.Message {
		mu.Lock()
		defer mu.Unlock()
		return append([]messaging.Message(nil), got...)
	}, sub
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Dead letters are kept from the first one on, even with nobody reading the
// dead-letter topic; Browse lists them without removing them.
func TestDeadLettersAreKeptAndBrowsable(t *testing.T) {
	b := newBroker(t, nil)
	ctx := context.Background()
	dlq := messagingtest.Topic(t) + ".dlq"
	for _, body := range []string{"a", "b", "c"} {
		if err := b.Publish(ctx, messaging.Message{Topic: dlq, Key: body, Body: []byte(body), Headers: map[string]string{messaging.HeaderError: "boom"}}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // browsing twice finds them both times
		msgs, err := b.Browse(ctx, dlq, 10)
		if err != nil || len(msgs) != 3 || msgs[0].Headers[messaging.HeaderError] != "boom" {
			t.Fatalf("%v %+v", err, msgs)
		}
	}
	if msgs, _ := b.Browse(ctx, dlq, 2); len(msgs) != 2 {
		t.Fatalf("limit: %d", len(msgs))
	}
	// Any group reading the dead-letter topic shares its one queue.
	got, _ := subscribeCollect(t, b, dlq, "graft-dlq-replay")
	waitFor(t, "the dead letters", func() bool { return len(got()) == 3 })
	if _, err := b.Browse(ctx, "not-a-dlq", 1); err == nil {
		t.Fatal("only dead-letter topics can be browsed")
	}
}

// The connection drops (the server closes it): the broker reconnects, the
// subscription resumes and publishing works again.
func TestReconnectsAndResumes(t *testing.T) {
	b := newBroker(t, func(o *Options) { o.Heartbeat = time.Second })
	topic := messagingtest.Topic(t)
	got, _ := subscribeCollect(t, b, topic, "g")
	ctx := context.Background()
	if err := b.Publish(ctx, messaging.Message{Topic: topic, Body: []byte("before")}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first message", func() bool { return len(got()) == 1 })

	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	_ = conn.Close() // as if the server dropped us
	waitFor(t, "a new connection", func() bool {
		return b.HealthCheck(ctx) == nil && func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.conn != conn }()
	})
	if err := b.Publish(ctx, messaging.Message{Topic: topic, Body: []byte("after")}); err != nil {
		t.Fatalf("publishing after the reconnect: %v", err)
	}
	waitFor(t, "the message after the reconnect", func() bool { return len(got()) == 2 })
}

// Two members of a group share its partitions (single active consumer with
// random priorities), and the survivor takes over when one leaves.
func TestMembersShareAndFailOver(t *testing.T) {
	b := newBroker(t, func(o *Options) { o.Partitions = 8 })
	topic := messagingtest.Topic(t)
	a, subA := subscribeCollect(t, b, topic, "workers")
	c, _ := subscribeCollect(t, b, topic, "workers")
	ctx := context.Background()
	for i := range 80 {
		if err := b.Publish(ctx, messaging.Message{Topic: topic, Key: string(rune('a' + i%26)), Body: []byte{byte(i)}}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "all 80", func() bool { return len(a())+len(c()) == 80 })
	if len(a()) == 0 || len(c()) == 0 {
		t.Logf("one member got every partition this time (a=%d c=%d): priorities are random", len(a()), len(c()))
	}
	_ = subA.Close(ctx)
	for i := range 20 {
		_ = b.Publish(ctx, messaging.Message{Topic: topic, Key: string(rune('a' + i)), Body: []byte{byte(i)}})
	}
	waitFor(t, "the survivor to take every partition", func() bool { return len(c()) >= 20 && len(a())+len(c()) == 100 })
}

func TestConfig(t *testing.T) {
	c := config.FromMap(map[string]any{"messaging": map[string]any{"rabbitmq": map[string]any{
		"url": "amqp://rabbit:5672/orders", "username": "svc", "password": "s3cret", "partitions": 8}}})
	o, err := OptionsFromSection(c, "messaging.rabbitmq", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer o.stopRotation()
	if o.Partitions != 8 || o.ExchangePrefix != "graft." || o.Heartbeat != 10*time.Second || o.creds == nil {
		t.Fatalf("%+v", o)
	}
	if u, p := o.creds.get(); u != "svc" || p != "s3cret" {
		t.Fatal(u, p)
	}
	if _, err := OptionsFromSection(config.FromMap(map[string]any{}), "messaging.rabbitmq", nil); err == nil {
		t.Fatal("url is required")
	}
	for in, want := range map[string]string{
		"amqp://user:pw@host:5672/v": "amqp://user:***@host:5672/v",
		"amqp://host:5672/":          "amqp://host:5672/",
	} {
		if got := redact(in); got != want {
			t.Errorf("redact(%q) = %q", in, got)
		}
	}
	if _, err := New(Options{URL: "amqp://127.0.0.1:1/"}); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("an unreachable server fails New: %v", err)
	}
}
