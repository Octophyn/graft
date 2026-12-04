package graft

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// logRecorder is a slog.Handler that keeps every record as "level msg k=v ...",
// with group prefixes, for assertions.
type logRecorder struct {
	mu     *sync.Mutex
	lines  *[]string
	level  slog.Level
	prefix string
	attrs  []string
}

func newLogRecorder(level slog.Level) *logRecorder {
	return &logRecorder{mu: new(sync.Mutex), lines: new([]string), level: level}
}

func (r *logRecorder) Enabled(_ context.Context, l slog.Level) bool { return l >= r.level }

func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	parts := append([]string{rec.Level.String(), rec.Message}, r.attrs...)
	rec.Attrs(func(a slog.Attr) bool { parts = append(parts, r.prefix+a.Key+"="+a.Value.String()); return true })
	r.mu.Lock()
	*r.lines = append(*r.lines, strings.Join(parts, " "))
	r.mu.Unlock()
	return nil
}

func (r *logRecorder) WithAttrs(as []slog.Attr) slog.Handler {
	c := *r
	c.attrs = append(append([]string(nil), r.attrs...), func() []string {
		var out []string
		for _, a := range as {
			out = append(out, r.prefix+a.Key+"="+a.Value.String())
		}
		return out
	}()...)
	return &c
}

func (r *logRecorder) WithGroup(name string) slog.Handler {
	c := *r
	c.prefix = r.prefix + name + "."
	return &c
}

func (r *logRecorder) all() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(*r.lines, "\n")
}

func newQuietApp(t *testing.T, primary slog.Handler) *App {
	t.Helper()
	a, err := New(Name("shop"), WithLogger(slog.New(primary)))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAddLogHandlerReceivesEveryRecordWithContext(t *testing.T) {
	primary := newLogRecorder(slog.LevelInfo)
	a := newQuietApp(t, primary)
	early := a.Logger().With("component", "billing").WithGroup("req") // derived before the sink exists

	sink := newLogRecorder(slog.LevelDebug)
	remove := a.AddLogHandler(sink)

	ctx := WithTenant(WithRequestID(context.Background(), "rid-1"), "acme")
	early.InfoContext(ctx, "charged", "amount", 42)
	a.Logger().DebugContext(ctx, "detail")

	got := sink.all()
	for _, want := range []string{"app=shop", "component=billing", "req.amount=42", "request_id=rid-1", "tenant=acme", "DEBUG detail"} {
		if !strings.Contains(got, want) {
			t.Errorf("the sink lacks %q:\n%s", want, got)
		}
	}
	if p := primary.all(); strings.Contains(p, "detail") || !strings.Contains(p, "charged") {
		t.Fatalf("the application's output keeps its own level:\n%s", p)
	}

	remove()
	remove() // twice is harmless
	a.Logger().Info("after")
	if strings.Contains(sink.all(), "after") {
		t.Fatal("a removed sink receives nothing")
	}
}

func TestNoSinkCostsNothingVisible(t *testing.T) {
	primary := newLogRecorder(slog.LevelWarn)
	a := newQuietApp(t, primary)
	if a.Logger().Enabled(context.Background(), slog.LevelInfo) {
		t.Fatal("without sinks the logger's level is the output's")
	}
	a.Logger().Warn("kept")
	if !strings.Contains(primary.all(), "kept") {
		t.Fatal(primary.all())
	}
}

func TestLogSinksUnderConcurrency(t *testing.T) {
	a := newQuietApp(t, slog.NewTextHandler(io.Discard, nil))
	log := a.Logger().With("k", "v")
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					log.Info("x")
				}
			}
		}()
	}
	for range 200 {
		a.AddLogHandler(newLogRecorder(slog.LevelInfo))()
	}
	close(stop)
	wg.Wait()
}
