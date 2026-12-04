package messaging

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

// Dead letters are listed without being consumed, and replayed to the topic
// they came from without the dead-letter headers, once.
func TestMessagingToolListsAndReplaysDeadLetters(t *testing.T) {
	b := NewMemory(1)
	ctx := context.Background()
	c := NewConsumers(b, Config{Concurrency: 1, MaxAttempts: 1, Partitions: 1}, quiet, NewMetrics())
	dead := Message{Topic: "orders.dlq", Key: "k1", Body: []byte(`{"n":1}`), Headers: map[string]string{
		HeaderID: "m-1", HeaderError: "boom", HeaderAttempts: "3", HeaderSourceTopic: "orders", HeaderGroup: "billing"}}
	if err := b.Publish(ctx, dead); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := c.RunTool(ctx, "messaging", args, &out)
		if !handled {
			t.Fatalf("messaging %v not handled", args)
		}
		return out.String(), err
	}
	if out, err := run("dlq", "list", "orders", "--wait", "300ms"); err != nil || !strings.Contains(out, "m-1") || !strings.Contains(out, "boom") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if _, err := run("dlq", "replay", "orders"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("replay without --yes: %v", err)
	}
	got := make(chan Message, 4)
	sub, err := b.Subscribe(ctx, SubscribeSpec{Topic: "orders", Group: "check", StartAt: Earliest}, func(_ context.Context, d Delivery) {
		got <- d.Message
		_ = d.Ack()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(ctx)
	if out, err := run("dlq", "replay", "orders", "--wait", "300ms", "--yes"); err != nil || !strings.Contains(out, "1 message(s) republished") {
		t.Fatalf("replay: %v\n%s", err, out)
	}
	select {
	case m := <-got:
		if m.Headers[HeaderID] != "m-1" || m.Headers[HeaderError] != "" || string(m.Body) != `{"n":1}` || m.Key != "k1" {
			t.Fatalf("replayed message: %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was republished to orders")
	}
	if out, err := run("dlq", "replay", "orders", "--wait", "300ms", "--yes"); err != nil || !strings.Contains(out, "0 message(s) republished") {
		t.Fatalf("a second replay resends nothing: %v\n%s", err, out)
	}
}
