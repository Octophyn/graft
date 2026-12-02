package integration

// Delivery guarantees on a real broker: a poison message is retried and then
// dead-lettered with its reason while the rest of its partition moves on, and
// the outbox's inbox turns duplicates (a producer retry, and Kafka redelivering
// a whole topic to a consumer group) into exactly one effect per message.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
	"github.com/Octophyn/graft/outbox"
)

type deliveryEvent struct {
	N int `json:"n"`
}

const poison = 13

func TestDeadLetterAndInboxOnKafkaRedelivery(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		ctx := context.Background()
		d := e.open(t, e.isolated(t, dsn), db.MigrationSet{})
		if _, err := d.Exec(ctx, "CREATE TABLE effects (n INT NOT NULL)"); err != nil { // no key: a duplicate effect would show
			t.Fatal(err)
		}
		o, err := outbox.New(d, outbox.Config{Retention: time.Hour, InboxRetention: time.Hour, AutoMigrate: true, Broker: "default",
			PollInterval: time.Second, BatchSize: 100, LeaseTTL: 2 * time.Second}, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Start(ctx); err != nil {
			t.Fatal(err)
		}
		in := outbox.NewInbox(o)
		broker := kafkaBroker(t)
		topic := messaging.NewTopic[deliveryEvent](messagingtest.Topic(t))
		group := "billing-" + e.name

		var dlqMu sync.Mutex
		var dead []messaging.Message
		dsub, err := broker.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic.DLQ(), Group: "dlq-reader", StartAt: messaging.Earliest},
			func(_ context.Context, dl messaging.Delivery) {
				dlqMu.Lock()
				dead = append(dead, dl.Message)
				dlqMu.Unlock()
				_ = dl.Ack()
			})
		if err != nil {
			t.Fatal(err)
		}
		defer dsub.Close(context.Background())

		var delivered atomic.Int64
		consume := func() *messaging.Consumers {
			c := messaging.NewConsumers(broker, messaging.Config{Concurrency: 4, MaxAttempts: 3, BackoffBase: 20 * time.Millisecond, Partitions: 4},
				quiet, messaging.NewMetrics())
			effect := outbox.Idempotent(in, "billing", func(ctx context.Context, v deliveryEvent) error {
				if v.N == poison {
					return errors.New("poison message")
				}
				_, err := d.Exec(ctx, "INSERT INTO effects (n) VALUES ("+d.Dialect().Placeholder(1)+")", v.N)
				return err
			})
			messaging.Subscribe(c, topic, group, func(ctx context.Context, v deliveryEvent) error {
				delivered.Add(1)
				return effect(ctx, v)
			}, messaging.From(messaging.Earliest))
			if err := c.Start(ctx); err != nil {
				t.Fatal(err)
			}
			return c
		}
		effects := func() (rows, distinct int) {
			if err := d.QueryRow(ctx, "SELECT COUNT(*), COUNT(DISTINCT n) FROM effects").Scan(&rows, &distinct); err != nil {
				t.Fatal(err)
			}
			return
		}

		c1 := consume()
		const total = 60
		for i := range total {
			if err := topic.Publish(ctx, broker, deliveryEvent{N: i}, messaging.WithID("evt-"+strconv.Itoa(i)), messaging.Key(strconv.Itoa(i%4))); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 10 { // a producer that retried: same ids again
			if err := topic.Publish(ctx, broker, deliveryEvent{N: i}, messaging.WithID("evt-"+strconv.Itoa(i)), messaging.Key(strconv.Itoa(i%4))); err != nil {
				t.Fatal(err)
			}
		}
		eventually(t, "every good message has its effect", 60*time.Second, func() bool { _, n := effects(); return n == total-1 })
		eventually(t, "the poison message is dead-lettered", 60*time.Second, func() bool {
			dlqMu.Lock()
			defer dlqMu.Unlock()
			return len(dead) == 1
		})
		dlqMu.Lock()
		h := dead[0].Headers
		dlqMu.Unlock()
		if !strings.Contains(h[messaging.HeaderError], "poison message") || h[messaging.HeaderAttempts] != "3" || h[messaging.HeaderGroup] != group {
			t.Fatalf("the dead letter carries why, after how many attempts, from which group: %v", h)
		}
		if rows, _ := effects(); rows != total-1 {
			t.Fatalf("%d effects for %d messages: the duplicate publishes were not de-duplicated", rows, total-1)
		}
		if err := c1.Stop(ctx); err != nil {
			t.Fatal(err)
		}

		// Kafka redelivers everything: the group's committed offsets go back
		// to the start (a lost commit, or an operator replaying the topic).
		cl, err := kgo.NewClient(kgo.SeedBrokers(need(t, "GRAFT_IT_KAFKA_BROKERS")))
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		adm := kadm.NewClient(cl)
		starts, err := adm.ListStartOffsets(ctx, topic.Name())
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.CommitAllOffsets(ctx, group, starts.Offsets()); err != nil {
			t.Fatalf("rewinding the group: %v", err)
		}
		before := delivered.Load()
		c2 := consume()
		defer c2.Stop(context.Background())
		eventually(t, "the whole topic is delivered again", 60*time.Second, func() bool {
			return delivered.Load()-before >= total+10+2 // every record, the poison one retried
		})
		eventually(t, "the poison message is dead-lettered again", 60*time.Second, func() bool {
			dlqMu.Lock()
			defer dlqMu.Unlock()
			return len(dead) == 2
		})
		rows, distinct := effects()
		if rows != total-1 || distinct != total-1 {
			t.Fatalf("after redelivery: %d effects (%d distinct), want %d: the inbox must absorb redelivery", rows, distinct, total-1)
		}
		t.Logf("%s: %d deliveries for %d messages, %d effects", e.name, delivered.Load(), total, rows)
	})
}
