package graft_test

import (
	"context"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/di"
)

type txUnit struct{ closed bool }

func (u *txUnit) Close() error { u.closed = true; return nil }

type txHandlers struct{ units di.Factory[*txUnit] }

func TestProvideTransientWithAFactoryAndAScope(t *testing.T) {
	var h *txHandlers
	app, err := graft.New(graft.NewModule("app",
		graft.ProvideTransient(func() *txUnit { return &txUnit{} }),
		graft.Provide(func(f di.Factory[*txUnit]) *txHandlers { return &txHandlers{units: f} }),
		graft.Invoke(func(x *txHandlers) { h = x }),
	))
	if err != nil {
		t.Fatal(err)
	}
	_ = app
	a, b := h.units.Must(), h.units.Must()
	if a == b {
		t.Fatal("a transient is built anew each time")
	}
	ctx, end := di.WithScope(context.Background())
	x, _ := di.Scoped(ctx, h.units)
	y, _ := di.Scoped(ctx, h.units)
	if x != y {
		t.Fatal("one per scope")
	}
	if err := end(); err != nil || !x.closed {
		t.Fatal("closed at the end of the scope")
	}
}
