package events

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

type orderPlaced struct{ ID int }
type orderCancelled struct{ ID int }

type auditable interface{ auditID() int }

func (o orderPlaced) auditID() int    { return o.ID }
func (o orderCancelled) auditID() int { return o.ID }

func newBus(opts ...Option) *Bus { return New(Config{Workers: 2, Queue: 8}, nil, opts...) }

func TestSynchronousSubscribersRunInOrderAndReturnErrors(t *testing.T) {
	b := newBus()
	var got []string
	Subscribe(b, func(_ context.Context, e orderPlaced) error { got = append(got, "first"); return nil })
	Subscribe(b, func(_ context.Context, e orderPlaced) error { got = append(got, "second"); return errors.New("boom") })
	Subscribe(b, func(_ context.Context, e orderPlaced) error { got = append(got, "third"); panic("bad") })
	Subscribe(b, func(_ context.Context, e orderCancelled) error { got = append(got, "other type"); return nil })
	err := Publish(context.Background(), b, orderPlaced{ID: 1})
	if strings.Join(got, ",") != "first,second,third" {
		t.Fatalf("order, and every subscriber runs: %v", got)
	}
	if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "panicked: bad") {
		t.Fatalf("errors (and panics) are returned joined: %v", err)
	}
}

func TestInterfaceSubscribersAndUnsubscribe(t *testing.T) {
	b := newBus()
	var ids []int
	stop := Subscribe(b, func(_ context.Context, e auditable) error { ids = append(ids, e.auditID()); return nil })
	ctx := context.Background()
	_ = Publish(ctx, b, orderPlaced{ID: 1})
	_ = Publish(ctx, b, orderCancelled{ID: 2})
	_ = Publish(ctx, b, "not auditable")
	stop()
	_ = Publish(ctx, b, orderPlaced{ID: 3})
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("an interface subscriber gets every implementing event, until unsubscribed: %v", ids)
	}
	if err := Publish[any](ctx, b, nil); err == nil {
		t.Fatal("a nil event is refused")
	}
}

func TestAsyncSubscribersKeepContextValuesAndDrainOnStop(t *testing.T) {
	b := newBus()
	var n atomic.Int32
	var rid atomic.Value
	Subscribe(b, func(ctx context.Context, e orderPlaced) error {
		time.Sleep(20 * time.Millisecond)
		rid.Store(graft.RequestID(ctx))
		n.Add(1)
		return errors.New("logged, not returned")
	}, Async())
	ctx, cancel := context.WithCancel(graft.WithRequestID(context.Background(), "req-7"))
	for i := range 10 {
		if err := Publish(ctx, b, orderPlaced{ID: i}); err != nil {
			t.Fatalf("an async subscriber's error is not the publisher's: %v", err)
		}
	}
	cancel() // the request ends; its async work does not
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	if err := b.Stop(sctx); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 10 || rid.Load() != "req-7" {
		t.Fatalf("Stop drains every delivery (%d), which keeps the request id (%v)", n.Load(), rid.Load())
	}
	if err := Publish(context.Background(), b, orderPlaced{}); !errors.Is(err, ErrStopped) {
		t.Fatalf("after Stop: %v", err)
	}
}

// A full queue makes the publisher wait (backpressure), up to its context.
func TestAsyncBackpressure(t *testing.T) {
	b := New(Config{Workers: 1, Queue: 1}, nil)
	release := make(chan struct{})
	Subscribe(b, func(context.Context, orderPlaced) error { <-release; return nil }, Async())
	ctx := context.Background()
	_ = Publish(ctx, b, orderPlaced{}) // taken by the worker
	time.Sleep(20 * time.Millisecond)
	_ = Publish(ctx, b, orderPlaced{}) // fills the queue
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := Publish(short, b, orderPlaced{}); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a full queue waits for the publisher's context: %v", err)
	}
	close(release)
	if err := b.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

// fakeTx stands in for db.AfterCommit: callbacks wait for commit or rollback.
type fakeTx struct {
	mu  sync.Mutex
	fns []func(context.Context)
}

type txKey struct{}

func (f *fakeTx) afterCommit(ctx context.Context, fn func(context.Context)) {
	if ctx.Value(txKey{}) == nil {
		fn(ctx)
		return
	}
	f.mu.Lock()
	f.fns = append(f.fns, fn)
	f.mu.Unlock()
}

func (f *fakeTx) finish(commit bool) {
	f.mu.Lock()
	fns := f.fns
	f.fns = nil
	f.mu.Unlock()
	if commit {
		for _, fn := range fns {
			fn(context.Background())
		}
	}
}

func TestAfterCommit(t *testing.T) {
	tx := &fakeTx{}
	b := newBus(WithAfterCommit(tx.afterCommit))
	var mu sync.Mutex
	var got []string
	record := func(s string) { mu.Lock(); got = append(got, s); mu.Unlock() }
	Subscribe(b, func(_ context.Context, e orderPlaced) error { record("sync"); return nil })
	Subscribe(b, func(_ context.Context, e orderPlaced) error { record("after-commit"); return errors.New("logged") }, AfterCommit())
	Subscribe(b, func(_ context.Context, e orderPlaced) error { record("after-commit-async"); return nil }, AfterCommit(), Async())
	inTx := context.WithValue(context.Background(), txKey{}, true)

	if err := Publish(inTx, b, orderPlaced{ID: 1}); err != nil {
		t.Fatalf("an after-commit subscriber cannot fail the publish: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("before the commit only the plain subscriber ran: %v", got)
	}
	tx.finish(true)
	_ = b.Wait(context.Background())
	if strings.Join(got, ",") != "sync,after-commit,after-commit-async" {
		t.Fatalf("after the commit: %v", got)
	}

	got = nil
	_ = Publish(inTx, b, orderPlaced{ID: 2})
	tx.finish(false)
	_ = b.Wait(context.Background())
	if strings.Join(got, ",") != "sync" {
		t.Fatalf("a rollback drops after-commit deliveries: %v", got)
	}

	got = nil
	_ = Publish(context.Background(), b, orderPlaced{ID: 3})
	_ = b.Wait(context.Background())
	if len(got) != 3 {
		t.Fatalf("outside a transaction everything runs at once: %v", got)
	}
}

func TestAfterCommitNeedsTheHook(t *testing.T) {
	defer func() {
		if p := recover(); p == nil || !strings.Contains(p.(string), "WithAfterCommit") {
			t.Fatalf("a wiring mistake panics at Subscribe: %v", p)
		}
	}()
	Subscribe(newBus(), func(context.Context, orderPlaced) error { return nil }, AfterCommit())
}

func TestModule(t *testing.T) {
	var bus *Bus
	app, err := graft.New(graft.WithLogger(nil), Module(), graft.NewModule("t", graft.Invoke(func(b *Bus) { bus = b })))
	if err != nil {
		t.Fatal(err)
	}
	_ = app
	if bus == nil || bus.cfg.Workers != 4 || bus.cfg.Queue != 1024 {
		t.Fatalf("defaults from the events section: %+v", bus)
	}
}

type surfaceEvent struct{ ID int }

func TestBusSurface(t *testing.T) {
	b := New(Config{}, nil)
	defer func() { _ = b.Stop(context.Background()) }()
	Subscribe(b, func(context.Context, surfaceEvent) error { return nil }, Named("index"))
	Subscribe(b, func(context.Context, surfaceEvent) error { return nil }, Named("mail"), Async())
	s := b.Surface()
	if len(s.Events) != 1 || s.Events[0].Type.Go.Name() != "surfaceEvent" || len(s.Events[0].Subscribers) != 2 || !s.Events[0].Subscribers[1].Async {
		t.Fatalf("%+v", s.Events)
	}
}
