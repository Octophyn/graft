package e2e

// Protecting calls to a flaky dependency (graft/resilience).
//
// One policy per dependency, composed outermost first:
//
//	Fallback  - answer from a default when everything below fails
//	Timeout   - bound the whole operation
//	Retry     - retry transient failures with backoff, capped by a retry budget
//	Breaker   - stop calling a dependency that keeps failing (shared, from the registry)
//	Bulkhead  - at most 2 concurrent calls: a slow dependency cannot eat every goroutine
//	Timeout   - bound each attempt
//
// Pick how the simulated dependency behaves with ?mode=
//
//	ok      always succeeds
//	flaky   fails the first attempt of every call, then succeeds (a retry fixes it)
//	down    always fails (after 3 failures the breaker opens and calls are not even tried)
//	slow    takes 2s (the attempt timeout fires, the fallback answers)
//
// Breaker, bulkhead and limiter state is on /metrics (graft_breaker_state...).
// Turn on load shedding for the whole service with resilience.shed.enabled.

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/resilience"
	"github.com/Octophyn/graft/web"
)

// Dependency simulates something that can be healthy, flaky, down or slow.
type Dependency struct{ calls atomic.Int64 }

func NewDependency() *Dependency { return &Dependency{} }

var errDependencyDown = errors.New("dependency unavailable")

// Fetch makes one attempt; attempt is 1 for the first try of a call.
func (d *Dependency) Fetch(ctx context.Context, mode string, attempt int) (string, error) {
	d.calls.Add(1)
	switch mode {
	case "down":
		return "", errDependencyDown
	case "flaky":
		if attempt == 1 {
			return "", errDependencyDown
		}
	case "slow":
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "live data", nil
}

// Protected is the dependency behind its resilience policy.
type Protected struct {
	dep     *Dependency
	policy  resilience.Policy[string]
	breaker *resilience.Breaker
}

func NewProtected(dep *Dependency, reg *resilience.Registry) *Protected {
	breaker := reg.Breaker(resilience.BreakerConfig{Name: "sample-dependency", Failures: 3, Cooldown: time.Hour})
	return &Protected{dep: dep, breaker: breaker, policy: resilience.New[string]().
		Fallback(func(_ context.Context, err error) (string, error) { return "default data", nil }).
		Timeout(time.Second).
		Retry(resilience.RetryConfig{MaxRetries: 2, Backoff: resilience.BackoffConfig{Base: 5 * time.Millisecond, Max: 20 * time.Millisecond}}).
		Breaker(breaker).
		Bulkhead(reg.Bulkhead(resilience.BulkheadConfig{Name: "sample-dependency", MaxConcurrent: 2})).
		Timeout(150 * time.Millisecond).
		Policy()}
}

// CallResult says what happened, so the sample is easy to read.
type CallResult struct {
	Value    string `json:"value"`
	Source   string `json:"source"`   // live | fallback
	Attempts int    `json:"attempts"` // how many times the dependency was actually called
	Breaker  string `json:"breaker"`  // closed | open | half-open
}

func (p *Protected) Call(ctx context.Context, mode string) CallResult {
	attempts := 0
	v, _ := p.policy.Execute(ctx, func(ctx context.Context) (string, error) {
		attempts++
		return p.dep.Fetch(ctx, mode, attempts)
	})
	src := "live"
	if v == "default data" {
		src = "fallback"
	}
	return CallResult{Value: v, Source: src, Attempts: attempts, Breaker: string(p.breaker.State())}
}

type ResilienceCallReq struct{ Mode web.Query[string] }

func (r *ResilienceCallReq) Fields() []web.Decl {
	return []web.Decl{web.QueryParam(&r.Mode).Default("ok").OneOf("ok", "flaky", "down", "slow").Doc("How the simulated dependency behaves")}
}

type HedgedResult struct {
	Value  string `json:"value"`
	Millis int64  `json:"millis"`
}

func ResilienceSampleModule() graft.Module {
	return graft.NewModule("samples-resilience",
		graft.Provide(NewDependency, NewProtected),
		graft.Invoke(func(r *web.Router, p *Protected, reg *resilience.Registry) {
			api := r.Group("/api/v1/samples/resilience")
			tags := []string{"samples"}

			web.Get(api, "/call", web.Endpoint[ResilienceCallReq, CallResult]{
				Name: "samples.resilience.call", Summary: "Call a flaky dependency through retry, breaker, bulkhead, timeouts and a fallback", Tags: tags,
				Run: func(ctx context.Context, in ResilienceCallReq) (CallResult, error) {
					return p.Call(ctx, in.Mode.Value), nil
				},
			})

			web.Get(api, "/breaker", web.Endpoint[web.Empty, CallResult]{
				Name: "samples.resilience.breaker", Summary: "State of the sample dependency's circuit breaker", Tags: tags,
				Run: func(context.Context, web.Empty) (CallResult, error) {
					return CallResult{Breaker: string(p.breaker.State()), Attempts: int(p.dep.calls.Load())}, nil
				},
			})

			// Hedging: the first attempt is slow (1s), so after 30ms a second one is
			// started in parallel and the fast one wins. Only for idempotent reads.
			hedged := resilience.Hedge[string](resilience.HedgeConfig{Delay: 30 * time.Millisecond})
			web.Get(api, "/hedged", web.Endpoint[web.Empty, HedgedResult]{
				Name: "samples.resilience.hedged", Summary: "Hedged read: a slow first attempt is overtaken by a second one", Tags: tags,
				Run: func(ctx context.Context, _ web.Empty) (HedgedResult, error) {
					var n atomic.Int32
					start := time.Now()
					v, err := hedged.Execute(ctx, func(ctx context.Context) (string, error) {
						if n.Add(1) == 1 {
							select {
							case <-time.After(time.Second):
								return "slow attempt", nil
							case <-ctx.Done():
								return "", ctx.Err()
							}
						}
						return "fast attempt", nil
					})
					return HedgedResult{Value: v, Millis: time.Since(start).Milliseconds()}, err
				},
			})
		}),
	)
}
