# HTTP client

Resilient outbound HTTP and JSON: retries with a budget, a circuit breaker per endpoint, timeouts, trace propagation, typed helpers and an SSRF guard. **Pre-1.0.**

```go
graft.Run(httpclient.Module(), ...)
```

What every client does for you: retries with backoff for idempotent calls
(a POST is retried only with an `Idempotency-Key` or `RetryUnsafe`), a retry
**budget** so a failing dependency is not hit with 3x traffic, a **circuit
breaker per endpoint**, a timeout per try and one for the whole call, trace +
request-id forwarding (so the upstream's spans join your trace), a response size
cap, and typed JSON helpers. Metrics are on `/metrics`.

## Building a client

```go
type Upstream struct{ c *httpclient.Client }

func NewUpstream(f *httpclient.Factory, cfg UpstreamConfig) (*Upstream, error) {
	c, err := f.Client("upstream",
		httpclient.BaseURL(cfg.BaseURL),
		httpclient.Retries(3),
		httpclient.Timeout(10*time.Second),
		httpclient.ForwardTenant("X-Tenant"))
	if err != nil { return nil, err }
	return &Upstream{c}, nil
}
```

Wrap each dependency in a small typed struct like this so the rest of the app
never sees HTTP.

Client options: `BaseURL(urls...)`, `Timeout`, `AttemptTimeout`, `Retries`,
`Backoff(base, max)`, `RetryBudget(ratio)`, `RetryUnsafe()`,
`Breaker(failures, cooldown)`, `MaxResponseBytes`, `Header(k, v)`, `UserAgent`,
`Transport(rt)`, `ForwardTenant(header)` (opt in: a tenant id must not go to
third parties), `BlockPrivateNetworks()`.

Outside a module you can build one directly: `httpclient.New(name, cfg, opts...)`.

## Calling

Typed helpers decode JSON into `Res`:

```go
user, err := httpclient.Get[User](ctx, c, "/users/7", httpclient.WithQuery("expand", "teams"))
u, err    := httpclient.Post[User](ctx, c, "/users", body, httpclient.IdempotencyKey(key))
_, err     = httpclient.Delete[struct{}](ctx, c, "/users/7")   // an empty body decodes to the zero value
res, err  := httpclient.Send[Res](ctx, c, "PATCH", "/users/7", body, httpclient.WithHeader("X-Reason", "gdpr"))
```

Request options: `WithQuery`, `WithHeader`, `IdempotencyKey`, `EnvelopeData`.

Another Graft service answers with the response envelope
(`{"status","msg","code","request_id","trace_id","data"}`, see
[Responses](../web/responses.md#the-response-envelope)). `httpclient.EnvelopeData()` decodes its `data` into
`Res` (null data is the zero value; a body that is not a success envelope is an error):

```go
user, err := httpclient.Get[User](ctx, c, "/api/v1/users/7", httpclient.EnvelopeData())
```

### Errors

```go
var se *httpclient.StatusError
switch {
case errors.As(err, &se) && se.Status < 500:  return errs.NotFound(...)       // the upstream rejected it
case errors.Is(err, httpclient.ErrCircuitOpen): return httpclient.ErrCircuitOpen // fail fast; 503 UPSTREAM_UNAVAILABLE
case err != nil:                              return errUpstreamFailed         // 502
}
httpclient.IsStatus(err, 404)
```

When the error body is a failure envelope, `se.Code` and `se.Msg` carry its stable code and
message (`EMAIL_TAKEN`), so a caller can branch on the upstream's code rather than its text.

Declare `httpclient.ErrCircuitOpen` in an endpoint's `Fails` when it can bubble up.

## Configuration

The defaults every client starts from:

```yaml
httpclient:
  timeout: 15s                  # whole call including retries
  attempt_timeout: 5s           # each try
  retries: 2
  backoff_base: 100ms
  backoff_max: 5s
  retry_budget: 0.2             # retries <= 20% of recent calls (plus a small floor)
  breaker_failures: 5           # consecutive failures that open an endpoint's circuit
  breaker_cooldown: 30s
  max_response_bytes: 10485760
  block_private_networks: false # true for clients whose destination comes from users
```

## SSRF protection

For webhooks, URL fetchers and anything where users choose the destination, use
`BlockPrivateNetworks()` (or the config key). It refuses loopback, private,
link-local (cloud metadata!), shared-address-space (`100.64.0.0/10`), `0.0.0.0/8`,
NAT64/6to4/Teredo and reserved ranges, and it ignores `HTTP_PROXY`/`HTTPS_PROXY`
because a proxy hides the destination from the guard.

## Related

For policies you compose yourself (hedging, bulkheads) see
[Resilience](resilience.md); httpclient uses the same breaker, retry budget
and backoff. For gRPC see [gRPC](grpc.md).
