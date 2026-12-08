package graft

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// closer records Close calls in order.
type closer struct {
	name string
	log  *closeLog
}

type closeLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *closeLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, s)
}

func (l *closeLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.calls, ",")
}

func (c *closer) Close() error { c.log.add(c.name); return nil }

type firstRes struct{ *closer }
type secondRes struct{ *closer }
type suppliedRes struct{ *closer }

type failingStart struct{ *closer }

func (f *failingStart) Start(context.Context) error { return errors.New("boom") }

type neverStarted struct{ *closer }

func (*neverStarted) Start(context.Context) error { return nil }

// A failed New releases what the container had built, newest first; a value
// the application supplied is its own and is not closed.
func TestFailedNewReleasesWhatItBuilt(t *testing.T) {
	l := &closeLog{}
	_, err := New(quiet, NewModule("m",
		Supply(&suppliedRes{&closer{"supplied", l}}),
		Provide(func() *firstRes { return &firstRes{&closer{"first", l}} }),
		Provide(func(*firstRes) *secondRes { return &secondRes{&closer{"second", l}} }),
		Invoke(func(*secondRes, *suppliedRes) error { return errors.New("invalid configuration") }),
	))
	if err == nil {
		t.Fatal("New must fail")
	}
	if got := l.String(); got != "second,first" {
		t.Fatalf("closed %q, want second,first (newest first, the supplied value left alone)", got)
	}
}

// A failed Start stops what started, then releases the component that failed
// and those never started.
func TestFailedStartReleasesWhatItBuilt(t *testing.T) {
	l := &closeLog{}
	a, err := New(quiet, NewModule("m",
		Provide(func() *firstRes { return &firstRes{&closer{"first", l}} }),
		Provide(func(*firstRes) *failingStart { return &failingStart{&closer{"failing", l}} }),
		Provide(func(*failingStart) *neverStarted { return &neverStarted{&closer{"never", l}} }),
	))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("start: %v", err)
	}
	if got := l.String(); got != "never,failing,first" {
		t.Fatalf("closed %q, want never,failing,first", got)
	}
}
