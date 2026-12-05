package lock

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/db/dbtest"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newLocker(t *testing.T) (*Locker, *db.DB) {
	t.Helper()
	d := dbtest.New(t)
	l, err := New(d, Config{AutoMigrate: true}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return l, d
}

func TestMutualExclusionAndFencing(t *testing.T) {
	l, _ := newLocker(t)
	ctx := context.Background()
	a, err := l.TryAcquire(ctx, "report", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if a.Fence() != 1 || a.Name() != "report" {
		t.Fatalf("first holder: fence %d", a.Fence())
	}
	if _, err := l.TryAcquire(ctx, "report", time.Second); !errors.Is(err, ErrHeld) {
		t.Fatalf("a held lock: %v", err)
	}
	other, err := l.TryAcquire(ctx, "other", time.Second)
	if err != nil {
		t.Fatalf("locks are independent by name: %v", err)
	}
	defer other.Release(ctx)

	// Held past several TTLs: the background renewal keeps it.
	time.Sleep(1500 * time.Millisecond)
	if _, err := l.TryAcquire(ctx, "report", time.Second); !errors.Is(err, ErrHeld) {
		t.Fatalf("a renewed lock is still held: %v", err)
	}
	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Release(ctx); err != nil {
		t.Fatal("Release twice is fine")
	}
	b, err := l.TryAcquire(ctx, "report", time.Second)
	if err != nil {
		t.Fatalf("released: %v", err)
	}
	defer b.Release(ctx)
	if b.Fence() != 2 {
		t.Fatalf("the next holder has a larger fencing token: %d", b.Fence())
	}
}

// A holder that dies (stops renewing without releasing) loses the lock when
// it expires, and the next holder gets a larger token.
func TestAnExpiredLockIsTakenOver(t *testing.T) {
	l, _ := newLocker(t)
	ctx := context.Background()
	a, err := l.TryAcquire(ctx, "job", 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	a.stopOnce.Do(func() { close(a.stop) }) // the process "dies"
	<-a.stopped
	if _, err := l.TryAcquire(ctx, "job", time.Second); !errors.Is(err, ErrHeld) {
		t.Fatalf("not expired yet: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	b, err := l.TryAcquire(ctx, "job", time.Second)
	if err != nil {
		t.Fatalf("expired: %v", err)
	}
	defer b.Release(ctx)
	if b.Fence() <= a.Fence() {
		t.Fatalf("fence %d after %d", b.Fence(), a.Fence())
	}
}

// When another holder takes the row, the next renewal notices: Lost is
// closed and the lock's context is cancelled with ErrLost.
func TestLossIsDetected(t *testing.T) {
	l, d := newLocker(t)
	ctx := context.Background()
	a, err := l.TryAcquire(ctx, "job", 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	lctx, cancel := a.Context(ctx)
	defer cancel()
	if _, err := d.Exec(ctx, "UPDATE graft_locks SET holder = 'someone-else' WHERE name = 'job'"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.Lost():
	case <-time.After(2 * time.Second):
		t.Fatal("the loss was not noticed")
	}
	<-lctx.Done()
	if !errors.Is(context.Cause(lctx), ErrLost) {
		t.Fatalf("cause: %v", context.Cause(lctx))
	}
	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}
	var holder string
	_ = d.QueryRow(ctx, "SELECT holder FROM graft_locks WHERE name = 'job'").Scan(&holder)
	if holder != "someone-else" {
		t.Fatal("releasing a lost lock must not touch the new holder's row")
	}
}

func TestDo(t *testing.T) {
	l, _ := newLocker(t)
	ctx := context.Background()
	var ran atomic.Int32
	err := l.Do(ctx, "sync", time.Second, func(ctx context.Context, fence int64) error {
		ran.Add(1)
		if err := l.Do(ctx, "sync", time.Second, func(context.Context, int64) error { ran.Add(1); return nil }); !errors.Is(err, ErrHeld) {
			t.Errorf("nested: %v", err)
		}
		return errors.New("boom")
	})
	if err == nil || err.Error() != "boom" || ran.Load() != 1 {
		t.Fatalf("%v %d", err, ran.Load())
	}
	if err := l.Do(ctx, "sync", time.Second, func(context.Context, int64) error { return nil }); err != nil {
		t.Fatalf("released after Do: %v", err)
	}
}

func TestValidation(t *testing.T) {
	l, _ := newLocker(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		ttl  time.Duration
	}{{"", time.Second}, {strings.Repeat("x", 192), time.Second}, {"ok", 10 * time.Millisecond}} {
		if _, err := l.TryAcquire(ctx, tc.name, tc.ttl); err == nil {
			t.Errorf("%q %v: want an error", tc.name, tc.ttl)
		}
	}
	if s := Schema("mysql"); !strings.Contains(s, "DATETIME(6) NOT NULL") || strings.Contains(s, "TIMESTAMP") {
		t.Fatal(s)
	}
}

func TestAcquireWaits(t *testing.T) {
	l, _ := newLocker(t)
	ctx := context.Background()
	a, _ := l.TryAcquire(ctx, "w", time.Second)
	go func() { time.Sleep(200 * time.Millisecond); _ = a.Release(ctx) }()
	b, err := l.Acquire(ctx, "w", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release(ctx)
	short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := l.Acquire(short, "w", time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("gives up when ctx is done: %v", err)
	}
}

// Two instances campaign; one leads. When it stops, the other takes over.
func TestElectionFailover(t *testing.T) {
	l, _ := newLocker(t)
	var leaders atomic.Int32
	var mu sync.Mutex
	var log []string
	work := func(who string) func(context.Context) error {
		return func(ctx context.Context) error {
			if n := leaders.Add(1); n != 1 {
				t.Errorf("%d leaders at once", n)
			}
			mu.Lock()
			log = append(log, who)
			mu.Unlock()
			<-ctx.Done()
			leaders.Add(-1)
			return nil
		}
	}
	ctxA, stopA := context.WithCancel(context.Background())
	ctxB, stopB := context.WithCancel(context.Background())
	defer stopB()
	a := l.Election("leader", work("a"), TTL(300*time.Millisecond))
	b := l.Election("leader", work("b"), TTL(300*time.Millisecond))
	doneA := make(chan struct{})
	go func() { _ = a.Run(ctxA); close(doneA) }()
	waitFor(t, a.IsLeader)
	doneB := make(chan struct{})
	go func() { _ = b.Run(ctxB); close(doneB) }()
	time.Sleep(400 * time.Millisecond)
	if b.IsLeader() {
		t.Fatal("two leaders")
	}
	stopA() // the leader shuts down and releases: the other takes over quickly
	<-doneA
	waitFor(t, b.IsLeader)
	stopB()
	<-doneB
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(log, ",") != "a,b" {
		t.Fatalf("leaders: %v", log)
	}
}

// Leader as a module: the function runs on the leading instance with its
// component injected.
func TestLeaderModule(t *testing.T) {
	d := dbtest.New(t)
	type service struct{ ran chan struct{} }
	svc := &service{ran: make(chan struct{})}
	app, err := graft.New(graft.WithLogger(quiet),
		graft.NewModule("deps", graft.Supply(d, svc)),
		graft.NewModule("lock", graft.ProvideConfig[Config]("lock"),
			graft.Provide(func(d *db.DB, cfg Config) (*Locker, error) { return New(d, cfg, quiet) })),
		Leader("sync", func(s *service, ctx context.Context) error {
			close(s.ran)
			<-ctx.Done()
			return nil
		}, TTL(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	select {
	case <-svc.ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the leader function did not run")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
