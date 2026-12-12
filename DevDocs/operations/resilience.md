# Resilience

Protect your service from its dependencies and from overload: retry, timeout, circuit breaker, bulkhead, rate limiter, adaptive concurrency, hedging, fallback and load shedding. **Pre-1.0.**

```go
graft.Run(resilience.Module(), ...)
```

## Composing a policy

`resilience.New[T]()` builds a `Policy[T]`. Policies wrap what is added before
them, so **the first added is the outermost**.

```go
func NewPayments(reg *resilience.Registry, api *PaymentsAPI) *Payments {
	return &Payments{api: api, policy: resilience.New[Receipt]().
		Fallback(func(ctx context.Context, err error) (Receipt, error) { return Receipt{Pending: true}, nil }).
		Timeout(2 * time.Second).                                                    // whole call
		Retry(resilience.RetryConfig{MaxRetries: 2, Backoff: resilience.BackoffConfig{Base: 50 * time.Millisecond}}).
		Breaker(reg.Breaker(resilience.BreakerConfig{Name: "payments", Failures: 5, Cooldown: 30 * time.Second})).
		Bulkhead(reg.Bulkhead(resilience.BulkheadConfig{Name: "payments", MaxConcurrent: 20, MaxWait: 100 * time.Millisecond})).
		Timeout(500 * time.Millisecond).                                             // each attempt
		Policy()}
}

func (p *Payments) Charge(ctx context.Context, c Charge) (Receipt, error) {
	return p.policy.Execute(ctx, func(ctx context.Context) (Receipt, error) { return p.api.Charge(ctx, c) })
}
```

Builder methods: `Fallback`, `Timeout`, `Retry`, `Breaker`, `Bulkhead`,
`RateLimit(limiter, wait)`, `Hedge`, `With(policy)`; finish with `Policy()` or
call `Execute` directly. Equivalent functional style:
`resilience.Chain(resilience.Fallback(...), resilience.Timeout[T](d), resilience.Retry[T](cfg), ...)`.
`resilience.Run(ctx, policy, fn)` is the form for functions returning only an
error.

| Policy | Purpose | Key settings |
|---|---|---|
| `Retry` | Try again on transient errors | `MaxRetries`, `Backoff{Base, Max, Jitter}`, `Budget`, `Retryable`, `Hint` (honour `Retry-After`), `OnRetry` |
| `Timeout` | Bound a call | duration |
| `Breaker` | Stop calling a failing dependency | `Failures` (consecutive) and/or `Ratio`+`Window`+`MinCalls`, `Cooldown`, `OnChange` |
| `Bulkhead` | Cap concurrent calls | `MaxConcurrent`, `MaxWait`, `MaxQueue` |
| `Limiter` | Token bucket | `rate`, `burst`; `wait` blocks instead of failing |
| `Hedge` | Start a second attempt for the slow tail | `Delay` (near p95), `Extra` |
| `Fallback` | Degrade instead of failing | function |

`resilience.Permanent(err)` marks an error as not worth retrying
(`IsPermanent`). `RetryBudget` is shared by all callers of one dependency and
caps retries as a fraction of traffic.

Errors from policies are typed (`ErrCircuitOpen` is `CIRCUIT_OPEN`, 503) so they
map straight to failure envelopes with that code and status.

## Adaptive concurrency

```go
lim := reg.Adaptive(resilience.AdaptiveConfig{Name: "api", Algorithm: resilience.Gradient, Initial: 100, Max: 1000})
```

Algorithms: `Gradient` (default), `AIMD`, `Fixed`. The limit follows observed
latency instead of a number you guessed.

## Load shedding

Reject early with 503/429 and `Retry-After` when saturated, instead of queueing
until everything times out.

```go
graft.Run(resilience.Module(), shed.Module(), ...)       // switch on with config
```

```yaml
resilience:
  shed:
    enabled: true            # off by default: the limit must suit your service
    algorithm: gradient      # gradient | aimd | fixed
    initial_limit: 100
    min_limit: 10
    max_limit: 1000
    status: 503              # or 429
    retry_after: 1s
```

Health probes are never shed (`shed.DefaultExempt`). Watch
`graft_concurrency_limit`. Code-level styles:

```go
r.Use(shed.Middleware(lim, shed.Options{}))                         // the whole server
admin := r.Group("/admin", shed.Isolate(reg.Bulkhead(cfg)))         // a bulkhead for a group of routes
```

## Choosing

- Calling HTTP: [httpclient](http-client.md) already retries, breaks and times
  out; add a policy only for fallback, hedging or bulkheads.
- Calling anything else (a SDK, a database you do not own, a queue): compose a
  policy as above.
- Protecting yourself from callers: `shed` and [security](../security/overview.md) rate
  limits.
