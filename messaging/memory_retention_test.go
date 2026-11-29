package messaging

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func publishN(t *testing.T, m *Memory, topic string, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		if err := m.Publish(context.Background(), Message{Topic: topic, Body: []byte(fmt.Sprint(i))}); err != nil {
			t.Fatal(err)
		}
	}
}

func retained(m *Memory, topic string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.topics[topic].parts[0].log)
}

// collect subscribes with an acking handler and sends every offset it sees.
func collect(t *testing.T, m *Memory, topic, group string, start StartAt) (<-chan int64, func()) {
	t.Helper()
	out := make(chan int64, 1<<16)
	sub, err := m.Subscribe(context.Background(), SubscribeSpec{Topic: topic, Group: group, StartAt: start, MaxInFlight: 1},
		func(_ context.Context, d Delivery) { out <- d.Message.Offset; _ = d.Ack() })
	if err != nil {
		t.Fatal(err)
	}
	return out, func() { _ = sub.Close(context.Background()) }
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Consumed messages beyond the retention window are released, and the offsets
// the consumer saw are still consecutive.
func TestMemoryTrimsConsumedMessages(t *testing.T) {
	m := NewMemory(1).Retain(10)
	out, stop := collect(t, m, "t", "g", Earliest)
	defer stop()
	publishN(t, m, "t", 0, 5000)
	waitFor(t, "consumption", func() bool { return m.Pending("t", "g") == 0 })
	if n := retained(m, "t"); n > 1100 {
		t.Fatalf("%d messages retained after all were consumed, retention is 10", n)
	}
	for want := int64(0); want < 5000; want++ {
		if got := <-out; got != want {
			t.Fatalf("offset %d, want %d", got, want)
		}
	}
}

// A message nobody acknowledged is never dropped, however old.
func TestMemoryKeepsUnconsumedMessages(t *testing.T) {
	m := NewMemory(1).Retain(0)
	release := make(chan struct{})
	seen := make(chan int64, 1<<16)
	sub, err := m.Subscribe(context.Background(), SubscribeSpec{Topic: "t", Group: "slow", StartAt: Earliest, MaxInFlight: 1},
		func(_ context.Context, d Delivery) { <-release; seen <- d.Message.Offset; _ = d.Ack() })
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	publishN(t, m, "t", 0, 3000)
	if n := retained(m, "t"); n != 3000 {
		t.Fatalf("%d messages retained while the group is stuck, want all 3000", n)
	}
	close(release)
	for want := int64(0); want < 3000; want++ {
		select {
		case got := <-seen:
			if got != want {
				t.Fatalf("offset %d, want %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("stalled at %d", want)
		}
	}
}

// With no group at all only the retention window applies, and a group that
// arrives later starts at the oldest message that is left.
func TestMemoryTrimsWithoutGroupsAndLateGroupStartsAtBase(t *testing.T) {
	m := NewMemory(1).Retain(10)
	publishN(t, m, "t", 0, 5000)
	n := retained(m, "t")
	if n > 1100 || n < 10 {
		t.Fatalf("%d messages retained, want about the window", n)
	}
	m.mu.Lock()
	base := m.topics["t"].parts[0].base
	m.mu.Unlock()
	if base != int64(5000-n) {
		t.Fatalf("base %d with %d retained of 5000", base, n)
	}
	out, stop := collect(t, m, "t", "late", Earliest)
	defer stop()
	if first := <-out; first != base {
		t.Fatalf("a late group began at offset %d, want the oldest retained, %d", first, base)
	}
	waitFor(t, "late group to catch up", func() bool { return m.Pending("t", "late") == 0 })
}
