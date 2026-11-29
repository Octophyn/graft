package messaging

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// tagged is a Memory broker that records which driver opened it.
type tagged struct {
	*Memory
	tag    string
	closed atomic.Bool
}

func (t *tagged) Close(ctx context.Context) error { t.closed.Store(true); return t.Memory.Close(ctx) }

func taggedDriver(name string, opened *[]*tagged) Driver {
	return BrokerDriver(name, func(_ context.Context, in OpenInput) (Broker, error) {
		b := &tagged{Memory: NewMemory(1), tag: name + "@" + in.Broker + ":" + in.Section(name)}
		*opened = append(*opened, b)
		return b, nil
	})
}

func startMsgApp(t *testing.T, cfg map[string]any, opts []ModuleOption, inv any) (*graft.App, error) {
	t.Helper()
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(cfg)), Module(opts...),
		graft.NewModule("t", graft.Invoke(inv)))
	if err != nil {
		return nil, err
	}
	if err := app.Start(context.Background()); err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	return app, nil
}

func TestDefaultBrokerIsMemory(t *testing.T) {
	var b Broker
	if _, err := startMsgApp(t, nil, nil, func(x Broker) { b = x }); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.(*Memory); !ok {
		t.Fatalf("default driver is memory, got %T", b)
	}
}

func TestConfigSelectsTheDriverAndPassesItsSection(t *testing.T) {
	var opened []*tagged
	var b Broker
	_, err := startMsgApp(t, map[string]any{"messaging.driver": "fake"}, []ModuleOption{WithDriver(taggedDriver("fake", &opened))},
		func(x Broker) { b = x })
	if err != nil {
		t.Fatal(err)
	}
	if tb, ok := b.(*tagged); !ok || tb.tag != "fake@default:messaging.fake" {
		t.Fatalf("driver not used / wrong section: %T %v", b, opened)
	}
}

func TestUnknownDriverFailsStartup(t *testing.T) {
	_, err := startMsgApp(t, map[string]any{"messaging.driver": "kafka"}, nil, func(Broker) {})
	if err == nil || !strings.Contains(err.Error(), `"kafka"`) || !strings.Contains(err.Error(), "memory") {
		t.Fatalf("want an error naming the driver and the registered ones, got %v", err)
	}
}

func TestExplicitBrokerWinsOverConfig(t *testing.T) {
	mem := NewMemory(1)
	var b Broker
	_, err := startMsgApp(t, map[string]any{"messaging.driver": "nonexistent"}, []ModuleOption{WithBroker(mem)}, func(x Broker) { b = x })
	if err != nil || b != Broker(mem) {
		t.Fatalf("WithBroker must win: %v %v", err, b)
	}
}

func TestDuplicateDriver(t *testing.T) {
	var o []*tagged
	_, err := startMsgApp(t, nil, []ModuleOption{WithDriver(taggedDriver("x", &o)), WithDriver(taggedDriver("x", &o))}, func(Broker) {})
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("got %v", err)
	}
}

func TestNamedBrokersWithOwnDriversAndConsumers(t *testing.T) {
	var opened []*tagged
	topic := NewTopic[Order]("orders")
	var bs *Brokers
	got := make(chan Order, 1)
	app, err := startMsgApp(t, map[string]any{
		"messaging.brokers.alerts.driver": "fake",
		"messaging.brokers.alerts.fake.x": "1",
	}, []ModuleOption{WithDriver(taggedDriver("fake", &opened))}, func(b *Brokers) {
		bs = b
		c, err := b.Consumers("alerts")
		if err != nil {
			t.Error(err)
			return
		}
		Subscribe(c, topic, "g", func(_ context.Context, o Order) error { got <- o; return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	alerts, err := bs.Get("alerts")
	if err != nil {
		t.Fatal(err)
	}
	if tb := alerts.(*tagged); tb.tag != "fake@alerts:messaging.brokers.alerts.fake" {
		t.Fatalf("named broker section: %s", tb.tag)
	}
	if err := topic.Publish(context.Background(), alerts, Order{ID: 7}); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-got:
		if o.ID != 7 {
			t.Fatalf("%+v", o)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the named broker's consumers must be started with the application")
	}
	def, _ := bs.Get("default")
	if def == alerts {
		t.Fatal("default and alerts are different brokers")
	}
	if err := bs.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := app.Stop(context.Background()); err != nil || !opened[0].closed.Load() {
		t.Fatalf("named brokers must close on stop: %v", err)
	}
}

func TestUnconfiguredAndInvalidNamedBrokers(t *testing.T) {
	var bs *Brokers
	if _, err := startMsgApp(t, nil, nil, func(b *Brokers) { bs = b }); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Get("nowhere"); err == nil || !strings.Contains(err.Error(), "messaging.brokers.nowhere.driver") {
		t.Fatalf("want a pointer to the missing key, got %v", err)
	}
	if _, err := bs.Get("Bad Name"); err == nil {
		t.Fatal("invalid name must fail")
	}
	if _, err := bs.Consumers("late"); err == nil {
		t.Fatal("unconfigured broker must fail")
	}
}

func TestConsumersAfterStartAreRejected(t *testing.T) {
	var opened []*tagged
	var bs *Brokers
	if _, err := startMsgApp(t, map[string]any{"messaging.brokers.a.driver": "fake"}, []ModuleOption{WithDriver(taggedDriver("fake", &opened))},
		func(b *Brokers) { bs = b }); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Consumers("a"); err == nil || !strings.Contains(err.Error(), "before the application starts") {
		t.Fatalf("got %v", err)
	}
}

func TestWithNamedBrokerInCode(t *testing.T) {
	mem := NewMemory(1)
	var bs *Brokers
	if _, err := startMsgApp(t, nil, []ModuleOption{WithNamedBroker("audit", mem)}, func(b *Brokers) { bs = b }); err != nil {
		t.Fatal(err)
	}
	if b, err := bs.Get("audit"); err != nil || b != Broker(mem) {
		t.Fatalf("%v %v", b, err)
	}
}

func TestMemoryDriverReadsPartitionsFromItsPrefix(t *testing.T) {
	var bs *Brokers
	if _, err := startMsgApp(t, map[string]any{"messaging.brokers.m.driver": "memory", "messaging.brokers.m.partitions": 2}, nil,
		func(b *Brokers) { bs = b }); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Get("m"); err != nil {
		t.Fatal(err)
	}
}
