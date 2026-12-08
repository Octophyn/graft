package messaging

import (
	"context"
	"log/slog"
	"testing"
)

type surfOrder struct{ ID int64 }

func TestCatalogSurface(t *testing.T) {
	placed := NewTopic[surfOrder]("surface.orders", WithVersion[surfOrder](3))
	NewTopic[surfOrder]("surface.published")
	c := NewConsumers(NewMemory(1), Config{Concurrency: 4, MaxAttempts: 5}, slog.New(slog.DiscardHandler), NewMetrics())
	Subscribe(c, placed, "billing", func(context.Context, surfOrder) error { return nil }, NoDeadLetter())
	cat := &catalog{}
	cat.setConsumers(c)
	got := map[string]int{}
	s := cat.Surface()
	for i, tp := range s.Topics {
		got[tp.Name] = i
	}
	o := s.Topics[got["surface.orders"]]
	if o.Message.Go.Name() != "surfOrder" || o.Version != 3 || o.ContentType != "application/json" || o.DeadLetter != "surface.orders.dlq" ||
		len(o.Consumers) != 1 || o.Consumers[0].Group != "billing" || o.Consumers[0].Concurrency != 4 || o.Consumers[0].MaxAttempts != 5 || o.Consumers[0].DeadLetter {
		t.Fatalf("%+v", o)
	}
	if p := s.Topics[got["surface.published"]]; len(p.Consumers) != 0 {
		t.Fatalf("%+v", p)
	}
}
