package resilience

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/errs"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *fakeClock { return &fakeClock{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) Advance(d time.Duration) { c.mu.Lock(); c.now = c.now.Add(d); c.mu.Unlock() }

var boom = errors.New("boom")

// ---- circuit breaker

// call runs one call through b with the given outcome (a rejected call records nothing).
func call(b *Breaker, success bool) bool {
	p, ok := b.Allow()
	if ok {
		p.Record(success)
	}
	return ok
}

func allowed(b *Breaker) bool { _, ok := b.Allow(); return ok }

func TestBreakerOpensAfterConsecutiveFailuresAndProbesAfterCooldown(t *testing.T) {
	clk := newClock()
	var changes []string
	b := NewBreaker(BreakerConfig{Name: "dep", Failures: 3, Cooldown: time.Minute, Clock: clk.Now,
		OnChange: func(n string, from, to State) { changes = append(changes, fmt.Sprintf("%s:%s>%s", n, from, to)) }})
	for range 2 {
		call(b, false)
	}
	if !allowed(b) || b.State() != Closed {
		t.Fatal("two failures do not open it")
	}
	call(b, true) // a success resets the run
	call(b, false)
	call(b, false)
	if b.State() != Closed {
		t.Fatal("failures must be consecutive")
	}
	call(b, false)
	if b.State() != Open || allowed(b) || b.Rejected() != 1 || b.Opened() != 1 {
		t.Fatalf("open: state=%s rejected=%d opened=%d", b.State(), b.Rejected(), b.Opened())
	}
	clk.Advance(2 * time.Minute)
	if b.State() != HalfOpen {
		t.Fatal(b.State())
	}
	var probe Permit
	admitted := 0
	for range 10 {
		if p, ok := b.Allow(); ok {
			probe = p
			admitted++
		}
	}
	if admitted != 1 {
		t.Fatalf("a half-open circuit admits a single probe, got %d", admitted)
	}
	probe.Record(false) // the probe fails: open again, cooldown restarts
	if b.State() != Open || b.Opened() != 2 {
		t.Fatalf("%s %d", b.State(), b.Opened())
	}
	clk.Advance(2 * time.Minute)
	probe, ok := b.Allow()
	if !ok {
		t.Fatal("next probe")
	}
	probe.Record(true)
	if b.State() != Closed || !allowed(b) {
		t.Fatal("a successful probe closes the circuit")
	}
	want := "dep:closed>open dep:open>half-open dep:half-open>open dep:open>half-open dep:half-open>closed"
	if got := fmt.Sprint(changes[0], " ", changes[1], " ", changes[2], " ", changes[3], " ", changes[4]); got != want || len(changes) != 5 {
		t.Fatalf("state changes:\n got %v\nwant %s", changes, want)
	}
}

func TestBreakerReleaseGivesTheProbeBack(t *testing.T) {
	clk := newClock()
	b := NewBreaker(BreakerConfig{Failures: 1, Cooldown: time.Second, Clock: clk.Now})
	call(b, false)
	clk.Advance(2 * time.Second)
	probe, ok := b.Allow()
	if !ok || allowed(b) {
		t.Fatal("one probe")
	}
	probe.Release()
	if !allowed(b) {
		t.Fatal("a released probe slot lets the next caller probe")
	}
}

// Calls that started before the circuit opened and finish after it must not
// decide anything: a slow success must not close it, a slow failure must not
// push back the probe, and neither may free the probe slot.
func TestBreakerIgnoresCallsFromBeforeTheCircuitOpened(t *testing.T) {
	clk := newClock()
	b := NewBreaker(BreakerConfig{Failures: 2, Cooldown: time.Minute, Clock: clk.Now})
	slowOK, _ := b.Allow()
	slowFail, _ := b.Allow()
	call(b, false)
	call(b, false) // opens
	if b.State() != Open {
		t.Fatal("open")
	}
	slowOK.Record(true)
	if b.State() != Open {
		t.Fatal("a success that started before the circuit opened must not close it")
	}
	clk.Advance(50 * time.Second)
	slowFail.Record(false)
	clk.Advance(20 * time.Second) // 70s after opening
	probe, ok := b.Allow()
	if !ok {
		t.Fatal("a stale failure must not push back the cooldown")
	}
	slowOK.Release()
	slowOK.Record(true)
	if allowed(b) {
		t.Fatal("a stale permit must not free the probe slot or close the circuit")
	}
	probe.Record(true)
	if b.State() != Closed {
		t.Fatal("the probe decides")
	}
	stale, _ := b.Allow()
	call(b, false)
	call(b, false) // open again: a new generation
	clk.Advance(2 * time.Minute)
	p2, _ := b.Allow()
	stale.Record(true) // from the closed generation before
	if b.State() != HalfOpen {
		t.Fatalf("a stale success must not close a half-open circuit either: %s", b.State())
	}
	p2.Record(true)
	if b.State() != Closed {
		t.Fatal(b.State())
	}
}

func TestBreakerRatioMode(t *testing.T) {
	b := NewBreaker(BreakerConfig{Ratio: 0.5, Window: 10, MinCalls: 6, Cooldown: time.Hour})
	for range 5 { // 5 failures out of 5: not enough calls yet
		call(b, false)
	}
	if b.State() != Closed {
		t.Fatal("MinCalls not reached")
	}
	call(b, true) // 5/6 failed
	if b.State() != Open {
		t.Fatal("a high failure ratio opens it even though failures were not the last calls")
	}
	// A dependency that fails 1 call in 4 stays closed.
	ok := NewBreaker(BreakerConfig{Ratio: 0.5, Window: 8, MinCalls: 4})
	for i := range 40 {
		call(ok, i%4 != 0)
	}
	if ok.State() != Closed {
		t.Fatal("25% failures is below the 50% ratio")
	}
}

func TestBreakerDisabledAndConcurrent(t *testing.T) {
	d := NewBreaker(BreakerConfig{})
	for range 100 {
		call(d, false)
	}
	if !allowed(d) || d.State() != Closed {
		t.Fatal("no thresholds: the breaker is off")
	}
	b := NewBreaker(BreakerConfig{Failures: 50, Ratio: 0.9, Window: 20, Cooldown: time.Millisecond})
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				call(b, (i+g)%3 != 0)
				_ = b.State()
			}
		}()
	}
	wg.Wait()
}

func TestRetryBudget(t *testing.T) {
	clk := newClock()
	b := &RetryBudget{Ratio: 0.5, MinPerSec: 1, Clock: clk.Now}
	if !b.Withdraw() || b.Withdraw() {
		t.Fatal("the floor allows one retry at first, then none")
	}
	if b.Denied() != 1 {
		t.Fatal(b.Denied())
	}
	b.Deposit()
	b.Deposit() // two calls buy one retry
	if !b.Withdraw() || b.Withdraw() {
		t.Fatal("retries are a fraction of calls")
	}
	clk.Advance(3 * time.Second)
	if !b.Withdraw() {
		t.Fatal("the floor refills with time")
	}
	var nilBudget *RetryBudget
	nilBudget.Deposit()
	if !nilBudget.Withdraw() || nilBudget.Denied() != 0 {
		t.Fatal("a nil budget is unlimited")
	}
}

// ---- retry

func noSleep(context.Context, time.Duration) error { return nil }

func TestBackoffGrowsCapsAndJitters(t *testing.T) {
	b := BackoffConfig{Base: 100 * time.Millisecond, Max: time.Second, Jitter: 0.2, Rand: func() float64 { return 0.5 }}
	for attempt, want := range []time.Duration{100, 200, 400, 800, 1000, 1000} {
		if got := b.Delay(attempt); got != want*time.Millisecond {
			t.Errorf("attempt %d: %v, want %v", attempt, got, want*time.Millisecond)
		}
	}
	lo, hi := BackoffConfig{Base: time.Second, Rand: func() float64 { return 0 }}, BackoffConfig{Base: time.Second, Rand: func() float64 { return 0.999999 }}
	if lo.Delay(0) != 800*time.Millisecond || hi.Delay(0) < 1190*time.Millisecond || hi.Delay(0) > 1200*time.Millisecond {
		t.Fatalf("jitter is +-20%%: %v %v", lo.Delay(0), hi.Delay(0))
	}
	if d := (BackoffConfig{}).Delay(100); d <= 0 || d > 6*time.Second {
		t.Fatalf("defaults and huge attempts stay sane: %v", d)
	}
}

func TestRetrySucceedsAfterFailures(t *testing.T) {
	var calls int
	var waits []time.Duration
	p := Retry[string](RetryConfig{MaxRetries: 3, Backoff: BackoffConfig{Base: 10 * time.Millisecond, Rand: func() float64 { return 0.5 }},
		Sleep: noSleep, OnRetry: func(_ int, _ error, w time.Duration) { waits = append(waits, w) }})
	v, err := p.Execute(context.Background(), func(context.Context) (string, error) {
		calls++
		if calls < 3 {
			return "", boom
		}
		return "ok", nil
	})
	if err != nil || v != "ok" || calls != 3 {
		t.Fatalf("%q %v %d", v, err, calls)
	}
	if len(waits) != 2 || waits[0] != 10*time.Millisecond || waits[1] != 20*time.Millisecond {
		t.Fatalf("exponential waits: %v", waits)
	}
}

func TestRetryStopsWhenItShould(t *testing.T) {
	run := func(cfg RetryConfig, ctx context.Context, err error) int {
		cfg.Sleep = noSleep
		n := 0
		_, _ = Retry[int](cfg).Execute(ctx, func(context.Context) (int, error) { n++; return 0, err })
		return n
	}
	bg := context.Background()
	if n := run(RetryConfig{MaxRetries: 2}, bg, boom); n != 3 {
		t.Fatalf("1 try + 2 retries: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 0}, bg, boom); n != 1 {
		t.Fatalf("no retries configured: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 5}, bg, Permanent(boom)); n != 1 {
		t.Fatalf("permanent errors are not retried: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 5}, bg, fmt.Errorf("wrapped: %w", ErrCircuitOpen)); n != 1 {
		t.Fatalf("an open circuit is not hammered: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 5}, bg, errs.NotFound("X", "x")); n != 1 {
		t.Fatalf("errs.Error that is not retryable: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 2}, bg, errs.Unavailable("X", "x")); n != 3 {
		t.Fatalf("errs.Error that is retryable: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 5, Retryable: func(error) bool { return false }}, bg, boom); n != 1 {
		t.Fatalf("custom classifier: %d", n)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if n := run(RetryConfig{MaxRetries: 5}, ctx, boom); n != 1 {
		t.Fatalf("a cancelled caller stops retrying: %d", n)
	}
	if n := run(RetryConfig{MaxRetries: 5, Budget: &RetryBudget{Ratio: 0, MinPerSec: 1, Clock: newClock().Now}}, bg, boom); n != 2 {
		t.Fatalf("the budget's floor allows exactly one retry: %d", n)
	}
	dl, cancel2 := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel2()
	if n := run(RetryConfig{MaxRetries: 5, Backoff: BackoffConfig{Base: time.Hour}}, dl, boom); n != 1 {
		t.Fatalf("a wait longer than the caller's deadline is not started: %d", n)
	}
}

func TestRetryHonoursTheDependencysHint(t *testing.T) {
	var waited time.Duration
	p := Retry[int](RetryConfig{MaxRetries: 1, Backoff: BackoffConfig{Base: time.Millisecond, Rand: func() float64 { return 0.5 }},
		Hint:  func(error) time.Duration { return 3 * time.Second },
		Sleep: func(_ context.Context, d time.Duration) error { waited = d; return nil }})
	_, _ = p.Execute(context.Background(), func(context.Context) (int, error) { return 0, boom })
	if waited != 3*time.Second {
		t.Fatalf("wait at least the hint: %v", waited)
	}
	p = Retry[int](RetryConfig{MaxRetries: 1, Hint: func(error) time.Duration { return time.Hour },
		Sleep: func(_ context.Context, d time.Duration) error { waited = d; return nil }})
	_, _ = p.Execute(context.Background(), func(context.Context) (int, error) { return 0, boom })
	if waited != 30*time.Second {
		t.Fatalf("a dependency cannot park us for an hour: %v", waited)
	}
}

func TestRetrySleepInterruptedByCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	p := Retry[int](RetryConfig{MaxRetries: 5, Backoff: BackoffConfig{Base: time.Hour}})
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start := time.Now()
	_, err := p.Execute(ctx, func(context.Context) (int, error) { calls++; return 0, boom })
	if !errors.Is(err, boom) || calls != 1 || time.Since(start) > time.Second {
		t.Fatalf("%v %d %v", err, calls, time.Since(start))
	}
}

// ---- timeout, fallback, chain

func TestTimeoutProducesATypedError(t *testing.T) {
	p := Timeout[int](20 * time.Millisecond)
	_, err := p.Execute(context.Background(), func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
	if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if e := errs.From(err); e.HTTPStatus != 504 {
		t.Fatalf("handlers answer 504: %d", e.HTTPStatus)
	}
	v, err := p.Execute(context.Background(), func(context.Context) (int, error) { return 7, nil })
	if v != 7 || err != nil {
		t.Fatal(v, err)
	}
	// The caller's own deadline is not relabelled.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err = Timeout[int](time.Hour).Execute(ctx, func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
	if errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller's deadline is the caller's: %v", err)
	}
	if _, err := Timeout[int](0).Execute(context.Background(), func(context.Context) (int, error) { return 1, nil }); err != nil {
		t.Fatal("zero means no timeout")
	}
}

func TestFallback(t *testing.T) {
	p := Fallback(func(_ context.Context, err error) (string, error) { return "cached:" + err.Error(), nil })
	if v, _ := p.Execute(context.Background(), func(context.Context) (string, error) { return "", boom }); v != "cached:boom" {
		t.Fatal(v)
	}
	if v, _ := p.Execute(context.Background(), func(context.Context) (string, error) { return "live", nil }); v != "live" {
		t.Fatal(v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Execute(ctx, func(context.Context) (string, error) { return "", ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Fatalf("no fallback for a caller that left: %v", err)
	}
}

func TestChainRunsTheFirstPolicyOutermost(t *testing.T) {
	var order []string
	layer := func(name string) Policy[int] {
		return PolicyFunc[int](func(ctx context.Context, fn func(context.Context) (int, error)) (int, error) {
			order = append(order, name+">")
			v, err := fn(ctx)
			order = append(order, "<"+name)
			return v, err
		})
	}
	_, _ = New[int]().With(layer("a")).With(layer("b")).With(layer("c")).Execute(context.Background(), func(context.Context) (int, error) {
		order = append(order, "fn")
		return 0, nil
	})
	if fmt.Sprint(order) != "[a> b> c> fn <c <b <a]" {
		t.Fatal(order)
	}
	if err := Run(context.Background(), Chain[struct{}](), func(context.Context) error { return boom }); !errors.Is(err, boom) {
		t.Fatal("Run passes errors through an empty chain")
	}
}

func TestBuilderComposesRealPolicies(t *testing.T) {
	br := NewBreaker(BreakerConfig{Name: "dep", Failures: 3, Cooldown: time.Hour})
	var calls int
	p := New[string]().
		Fallback(func(_ context.Context, err error) (string, error) { return "fallback", nil }).
		Retry(RetryConfig{MaxRetries: 1, Sleep: noSleep}).
		Breaker(br).
		Bulkhead(NewBulkhead(BulkheadConfig{MaxConcurrent: 2})).
		Timeout(time.Second)
	fail := func(context.Context) (string, error) { calls++; return "", boom }
	for range 3 {
		if v, err := p.Execute(context.Background(), fail); v != "fallback" || err != nil {
			t.Fatal(v, err)
		}
	}
	// 2 attempts per call until the breaker opened after 3 failures
	if calls != 3 || br.State() != Open {
		t.Fatalf("calls=%d state=%s", calls, br.State())
	}
	if v, _ := p.Execute(context.Background(), func(context.Context) (string, error) { calls++; return "live", nil }); v != "fallback" || calls != 3 {
		t.Fatal("an open circuit short-circuits to the fallback without calling")
	}
}

func TestBreakerPolicyIgnoresCancellationAndPermanentErrors(t *testing.T) {
	br := NewBreaker(BreakerConfig{Failures: 2, Cooldown: time.Hour})
	p := UseBreaker[int](br)
	for range 5 {
		_, _ = p.Execute(context.Background(), func(context.Context) (int, error) { return 0, Permanent(errors.New("404")) })
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 5 {
		_, _ = p.Execute(ctx, func(ctx context.Context) (int, error) { return 0, ctx.Err() })
	}
	if br.State() != Closed {
		t.Fatal("a 404 or a cancelled caller is not a failing dependency")
	}
	for range 2 {
		_, _ = p.Execute(context.Background(), func(context.Context) (int, error) { return 0, boom })
	}
	_, err := p.Execute(context.Background(), func(context.Context) (int, error) { return 1, nil })
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatal(err)
	}
}

// ---- bulkhead

func TestBulkheadRejectsWaitsAndReleases(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{Name: "b", MaxConcurrent: 2})
	r1, _ := b.Acquire(context.Background())
	r2, _ := b.Acquire(context.Background())
	if _, err := b.Acquire(context.Background()); !errors.Is(err, ErrBulkheadFull) || b.Rejected() != 1 {
		t.Fatalf("full and no wait allowed: %v", err)
	}
	if b.InFlight() != 2 {
		t.Fatal(b.InFlight())
	}
	r1()
	r3, err := b.Acquire(context.Background())
	if err != nil {
		t.Fatal("a released slot is reusable")
	}
	r2()
	r3()

	w := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: time.Second})
	hold, _ := w.Acquire(context.Background())
	got := make(chan error, 1)
	go func() {
		r, err := w.Acquire(context.Background())
		got <- err
		if r != nil {
			r()
		}
	}()
	time.Sleep(30 * time.Millisecond)
	if w.Waiting() != 1 {
		t.Fatalf("one caller queued: %d", w.Waiting())
	}
	hold()
	if err := <-got; err != nil {
		t.Fatalf("a waiter gets the freed slot: %v", err)
	}

	short := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: 20 * time.Millisecond})
	_, _ = short.Acquire(context.Background())
	if _, err := short.Acquire(context.Background()); !errors.Is(err, ErrBulkheadFull) {
		t.Fatalf("MaxWait expires: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	long := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: time.Hour})
	_, _ = long.Acquire(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := long.Acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller stops waiting: %v", err)
	}
	q := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: time.Hour, MaxQueue: 1})
	_, _ = q.Acquire(context.Background())
	go func() { _, _ = q.Acquire(context.Background()) }()
	time.Sleep(30 * time.Millisecond)
	if _, err := q.Acquire(context.Background()); !errors.Is(err, ErrBulkheadFull) {
		t.Fatalf("the queue is bounded: %v", err)
	}
}

func TestBulkheadNeverExceedsItsLimit(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 3, MaxWait: time.Second})
	var in, peak atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = UseBulkhead[int](b).Execute(context.Background(), func(context.Context) (int, error) {
				n := in.Add(1)
				for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
				}
				time.Sleep(2 * time.Millisecond)
				in.Add(-1)
				return 0, nil
			})
		}()
	}
	wg.Wait()
	if peak.Load() > 3 || b.InFlight() != 0 {
		t.Fatalf("peak=%d inflight=%d", peak.Load(), b.InFlight())
	}
}

// ---- rate limiter

func TestLimiterTokenBucket(t *testing.T) {
	clk := newClock()
	l := NewLimiter("l", 10, 3) // 10/s, burst 3
	l.SetClock(clk.Now)
	for i := range 3 {
		if !l.Allow() {
			t.Fatalf("burst token %d", i)
		}
	}
	if l.Allow() {
		t.Fatal("burst spent")
	}
	if ra := l.RetryAfter(); ra < 90*time.Millisecond || ra > 110*time.Millisecond {
		t.Fatalf("one token every 100ms: %v", ra)
	}
	clk.Advance(250 * time.Millisecond)
	if !l.Allow() || !l.Allow() || l.Allow() {
		t.Fatal("250ms buys two tokens")
	}
	clk.Advance(time.Hour)
	n := 0
	for l.Allow() {
		n++
	}
	if n != 3 {
		t.Fatalf("the bucket never holds more than the burst: %d", n)
	}
	if l.Allowed() != 8 || l.Rejected() != 3 {
		t.Fatalf("%d %d", l.Allowed(), l.Rejected())
	}
}

func TestLimiterWait(t *testing.T) {
	l := NewLimiter("l", 100, 1) // a token every 10ms
	if err := l.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := l.Wait(context.Background()); err != nil || time.Since(start) < 5*time.Millisecond {
		t.Fatalf("the second call waits for a token: %v %v", err, time.Since(start))
	}
	// A deadline sooner than the token arrives is refused up front.
	slow := NewLimiter("slow", 0.1, 1)
	_ = slow.Allow()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	if err := slow.Wait(ctx); !errors.Is(err, ErrRateLimited) || time.Since(start) > 40*time.Millisecond {
		t.Fatalf("fail fast instead of waiting for nothing: %v %v", err, time.Since(start))
	}
	// A refused wait does not consume a token.
	if slow.RetryAfter() > 11*time.Second {
		t.Fatalf("%v", slow.RetryAfter())
	}
	p := UseLimiter[int](NewLimiter("p", 1, 1), false)
	_, _ = p.Execute(context.Background(), func(context.Context) (int, error) { return 1, nil })
	if _, err := p.Execute(context.Background(), func(context.Context) (int, error) { return 1, nil }); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("non-waiting policy rejects: %v", err)
	}
	if e := errs.From(ErrRateLimited); e.HTTPStatus != 429 {
		t.Fatal(e.HTTPStatus)
	}
}

// ---- hedging

func TestHedgeUsesTheFasterAttempt(t *testing.T) {
	var calls atomic.Int32
	var cancelled atomic.Int32
	p := Hedge[string](HedgeConfig{Delay: 20 * time.Millisecond})
	start := time.Now()
	v, err := p.Execute(context.Background(), func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 { // the first attempt is slow
			select {
			case <-time.After(2 * time.Second):
				return "slow", nil
			case <-ctx.Done():
				cancelled.Add(1)
				return "", ctx.Err()
			}
		}
		return "fast", nil
	})
	if v != "fast" || err != nil || time.Since(start) > time.Second {
		t.Fatalf("%q %v %v", v, err, time.Since(start))
	}
	test(t, func() bool { return cancelled.Load() == 1 }, "the losing attempt must be cancelled")

	calls.Store(0)
	v, _ = p.Execute(context.Background(), func(context.Context) (string, error) { calls.Add(1); return "quick", nil })
	if v != "quick" || calls.Load() != 1 {
		t.Fatalf("a fast first attempt is never hedged: %d calls", calls.Load())
	}
}

func TestHedgeStartsTheNextAttemptOnFailureAndJoinsErrors(t *testing.T) {
	var calls atomic.Int32
	p := Hedge[int](HedgeConfig{Delay: time.Hour, Extra: 2})
	start := time.Now()
	v, err := p.Execute(context.Background(), func(context.Context) (int, error) {
		if calls.Add(1) < 3 {
			return 0, boom
		}
		return 42, nil
	})
	if v != 42 || err != nil || time.Since(start) > time.Second {
		t.Fatalf("a failed attempt does not wait for the delay: %v %v %v", v, err, time.Since(start))
	}
	calls.Store(0)
	e1, e2 := errors.New("first"), errors.New("second")
	_, err = Hedge[int](HedgeConfig{Delay: time.Hour}).Execute(context.Background(), func(context.Context) (int, error) {
		if calls.Add(1) == 1 {
			return 0, e1
		}
		return 0, e2
	})
	if !errors.Is(err, e1) || !errors.Is(err, e2) || calls.Load() != 2 {
		t.Fatalf("all attempts failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = Hedge[int](HedgeConfig{Delay: time.Hour}).Execute(ctx, func(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
}

// test polls cond (the effect is asynchronous).
func test(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

// MaxQueue holds under concurrency: callers that all find the queue short
// must not all join it.
func TestBulkheadQueueBoundHoldsUnderConcurrency(t *testing.T) {
	b := NewBulkhead(BulkheadConfig{MaxConcurrent: 1, MaxWait: time.Second, MaxQueue: 3})
	release, err := b.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var peak atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					if w := int64(b.Waiting()); w > peak.Load() {
						peak.Store(w)
					}
					time.Sleep(time.Millisecond)
				}
			}()
			if r, err := b.Acquire(ctx); err == nil {
				r()
			}
		}()
	}
	close(start)
	wg.Wait()
	release()
	if p := peak.Load(); p > 3 {
		t.Fatalf("the queue reached %d callers, MaxQueue is 3", p)
	}
}
