package di

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var built atomic.Int64

type unitOfWork struct {
	n      int64
	closed bool
	log    *[]string
}

func (u *unitOfWork) Close() error {
	u.closed = true
	if u.log != nil {
		*u.log = append(*u.log, "uow")
	}
	return nil
}

type clock struct{}

type usesTransient struct{ a, b *unitOfWork }

func newUOW(clock) *unitOfWork { return &unitOfWork{n: built.Add(1)} }

func TestTransientBuildsANewValueEachTime(t *testing.T) {
	c := New()
	_ = c.Supply(clock{})
	_ = c.Provide(newUOW, Transient())
	_ = c.Provide(func(a, b *unitOfWork) *usesTransient { return &usesTransient{a, b} })
	var f Factory[*unitOfWork]
	_ = c.Provide(func(fa Factory[*unitOfWork]) string { f = fa; return "handlers" })
	if err := c.Build(); err != nil {
		t.Fatal(err)
	}
	u, _ := Get[*usesTransient](c)
	if u.a == u.b {
		t.Fatal("each injection point gets its own transient value")
	}
	x, err := f.New()
	y := f.Must()
	if err != nil || x == y || x == u.a {
		t.Fatalf("each Factory.New builds another: %v", err)
	}
	for _, inst := range c.Instances() {
		if _, ok := inst.(*unitOfWork); ok {
			t.Fatal("a transient value is not a singleton instance (no lifecycle)")
		}
	}

	// Concurrent New calls are safe (the race detector checks).
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() { _, _ = f.New() })
	}
	wg.Wait()

	// A Factory of a singleton returns the singleton.
	sf := Factory[*usesTransient]{c: c}
	if a, b := sf.Must(), sf.Must(); a != b {
		t.Fatal("singleton")
	}
}

func TestFactoryNeedsAProvider(t *testing.T) {
	c := New()
	_ = c.Provide(func(Factory[*unitOfWork]) string { return "" })
	if err := c.Build(); err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Fatalf("a Factory of an unprovided type fails at startup: %v", err)
	}
	var zero Factory[int]
	if _, err := zero.New(); err == nil {
		t.Fatal("an uninjected Factory reports it")
	}
}

func TestScoped(t *testing.T) {
	c := New()
	_ = c.Supply(clock{})
	var log []string
	_ = c.Provide(func(clock) *unitOfWork { return &unitOfWork{n: built.Add(1), log: &log} }, Transient())
	if err := c.Build(); err != nil {
		t.Fatal(err)
	}
	f := Factory[*unitOfWork]{c: c}
	if _, err := Scoped(context.Background(), f); !errors.Is(err, ErrNoScope) {
		t.Fatalf("outside a scope: %v", err)
	}

	ctx, end := WithScope(context.Background())
	var wg sync.WaitGroup
	got := make([]*unitOfWork, 32)
	for i := range got {
		wg.Go(func() { got[i], _ = Scoped(ctx, f) })
	}
	wg.Wait()
	for _, u := range got {
		if u != got[0] || u == nil {
			t.Fatal("one value per scope, even under concurrent first use")
		}
	}
	other, end2 := WithScope(context.Background())
	if o, _ := Scoped(other, f); o == got[0] {
		t.Fatal("another scope has its own")
	}
	if err := end(); err != nil || !got[0].closed || len(log) != 1 {
		t.Fatalf("ending the scope closes its values once: %v %v", err, log)
	}
	_ = end() // twice is fine
	if len(log) != 1 {
		t.Fatal("closed once")
	}
	if _, err := Scoped(ctx, f); err == nil {
		t.Fatal("no new value after the scope ended")
	}
	_ = end2()
}

type failingCloser struct{}

func (failingCloser) Close() error { return errors.New("close failed") }

func TestScopeEndReportsCloseErrorsAndConstructorErrors(t *testing.T) {
	c := New()
	_ = c.Provide(func() (failingCloser, error) { return failingCloser{}, nil }, Transient())
	_ = c.Provide(func() (*unitOfWork, error) { return nil, errors.New("no database") }, Transient())
	if err := c.Build(); err != nil {
		t.Fatal(err)
	}
	ctx, end := WithScope(context.Background())
	_, _ = Scoped(ctx, Factory[failingCloser]{c: c})
	if _, err := Scoped(ctx, Factory[*unitOfWork]{c: c}); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Fatalf("a constructor error is returned: %v", err)
	}
	if err := end(); err == nil || !strings.Contains(err.Error(), "close failed") {
		t.Fatalf("close errors are returned: %v", err)
	}
}
