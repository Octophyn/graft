package e2e

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/db/dbtest"
	"github.com/Octophyn/graft/events"
)

type noteSaved struct{ ID int64 }

// events.AfterCommit with the real db.AfterCommit: delivered when the
// transaction commits, dropped when it rolls back, and only once the outermost
// transaction commits when they nest.
func TestEventsAfterARealCommit(t *testing.T) {
	d := dbtest.New(t)
	bus := events.New(events.Config{}, nil, events.WithAfterCommit(db.AfterCommit))
	var delivered atomic.Int32
	events.Subscribe(bus, func(context.Context, noteSaved) error { delivered.Add(1); return nil }, events.AfterCommit())
	ctx := context.Background()

	if err := d.Tx(ctx, func(ctx context.Context) error {
		if err := events.Publish(ctx, bus, noteSaved{ID: 1}); err != nil {
			return err
		}
		if delivered.Load() != 0 {
			t.Error("delivered before the commit")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if delivered.Load() != 1 {
		t.Fatalf("after commit: %d", delivered.Load())
	}

	_ = d.Tx(ctx, func(ctx context.Context) error {
		_ = events.Publish(ctx, bus, noteSaved{ID: 2})
		return errors.New("roll back")
	})
	if delivered.Load() != 1 {
		t.Fatalf("a rollback must drop the event: %d", delivered.Load())
	}

	_ = d.Tx(ctx, func(ctx context.Context) error {
		_ = d.Tx(ctx, func(ctx context.Context) error { return events.Publish(ctx, bus, noteSaved{ID: 3}) })
		if delivered.Load() != 1 {
			t.Error("an inner transaction's end is not the commit")
		}
		return nil
	})
	if delivered.Load() != 2 {
		t.Fatalf("nested: %d", delivered.Load())
	}
}
