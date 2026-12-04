package integration

// The operator commands that reach a real broker: listing and replaying
// dead letters (graft messaging dlq ...) on Kafka and NATS.

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
	gnats "github.com/Octophyn/graft/messaging/nats"
)

func dlqListAndReplay(t *testing.T, b messaging.Broker) {
	t.Helper()
	ctx := context.Background()
	topic := messagingtest.Topic(t)
	c := messaging.NewConsumers(b, messaging.Config{Concurrency: 1, MaxAttempts: 1, Partitions: 4}, quiet, messaging.NewMetrics())
	for _, id := range []string{"m-1", "m-2"} {
		if err := b.Publish(ctx, messaging.Message{Topic: topic + ".dlq", Key: id, Body: []byte(id), Headers: map[string]string{
			messaging.HeaderID: id, messaging.HeaderError: "handler failed", messaging.HeaderSourceTopic: topic}}); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if _, err := c.RunTool(ctx, "messaging", args, &out); err != nil {
			t.Fatalf("messaging %v: %v\n%s", args, err, out.String())
		}
		return out.String()
	}
	if out := run("dlq", "list", topic, "--wait", "3s"); !strings.Contains(out, "m-1") || !strings.Contains(out, "m-2") {
		t.Fatalf("list:\n%s", out)
	}
	got := make(chan string, 8)
	sub, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "replayed", StartAt: messaging.Earliest},
		func(_ context.Context, d messaging.Delivery) {
			got <- d.Message.Headers[messaging.HeaderID]
			_ = d.Ack()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	if out := run("dlq", "replay", topic, "--wait", "3s", "--yes"); !strings.Contains(out, "2 message(s) republished") {
		t.Fatalf("replay:\n%s", out)
	}
	seen := map[string]bool{}
	deadline := time.After(30 * time.Second)
	for len(seen) < 2 {
		select {
		case id := <-got:
			seen[id] = true
		case <-deadline:
			t.Fatalf("republished: %v", seen)
		}
	}
	if out := run("dlq", "replay", topic, "--wait", "3s", "--yes"); !strings.Contains(out, "0 message(s) republished") {
		t.Fatalf("a second replay resends nothing:\n%s", out)
	}
}

func TestDLQToolOnKafka(t *testing.T) { dlqListAndReplay(t, kafkaBroker(t)) }

func TestDLQToolOnNATS(t *testing.T) {
	b, err := gnats.New(gnats.Options{URL: need(t, "GRAFT_IT_NATS_URL"), Partitions: 4, AckWait: 2 * time.Second, Memory: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	dlqListAndReplay(t, b)
}

// db query (graft db query, graft console) on the real drivers: their value
// types ([]byte from MySQL, time.Time, NULL) print, and a write needs --yes.
func TestDBQueryToolOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d := e.open(t, dsn, db.MigrationSet{})
		tbl := e.table(t, d, "CREATE TABLE {t} (id "+e.serial+", name "+e.text+", at "+e.ts+")")
		run := func(args ...string) (string, error) {
			var out bytes.Buffer
			_, err := d.RunTool(context.Background(), "db", append([]string{"query"}, args...), &out)
			return out.String(), err
		}
		if _, err := run("INSERT INTO " + tbl + " (name, at) VALUES ('a', CURRENT_TIMESTAMP)"); err == nil {
			t.Fatal("a write without --yes ran")
		}
		if out, err := run("INSERT INTO "+tbl+" (name, at) VALUES ('alpha', CURRENT_TIMESTAMP), (NULL, CURRENT_TIMESTAMP)", "--yes"); err != nil || !strings.Contains(out, "2 row(s) affected") {
			t.Fatalf("insert: %v %s", err, out)
		}
		out, err := run("SELECT name, at FROM " + tbl + " ORDER BY id")
		if err != nil || !strings.Contains(out, "alpha") || !strings.Contains(out, "NULL") || !strings.Contains(out, "(2 row(s))") || !strings.Contains(out, "T") {
			t.Fatalf("select: %v\n%s", err, out)
		}
		if out, err := run("SELECT name FROM "+tbl+" WHERE name IS NOT NULL", "--json"); err != nil || !strings.Contains(out, `"name": "alpha"`) {
			t.Fatalf("json (MySQL returns text as bytes): %v\n%s", err, out)
		}
	})
}
