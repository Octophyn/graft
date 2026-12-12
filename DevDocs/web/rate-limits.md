# Rate limits per endpoint

Limit how often a caller may call one endpoint, by identity or client address, with a token bucket that answers 429 and `Retry-After`.

```go
web.Post(api, "/login", web.Endpoint[LoginReq, Token]{
    Public:    true,
    RateLimit: web.PerMinute(5).CountByIP(), // 5 per minute per client IP
    Run:       s.Login,
})
web.Post(api, "/reports", web.Endpoint[ReportReq, Report]{
    Auth:      web.Authenticated(),
    RateLimit: web.PerHour(100).WithBurst(10), // per signed-in user
    Run:       s.Report,
})
```

- A token bucket per caller: the authenticated identity when there is one,
  otherwise the client IP (IPv6 per /64). `CountByIP()` counts by IP even for
  signed-in callers (login, OTP, sign-up: anything where accounts are cheap or
  one account must not lock out another).
- Past the limit: **429** `RATE_LIMITED` with `Retry-After` (seconds), before
  the body is read or the handler runs. The security module audits it as
  `rate_limited`.
- With the security module, the client IP follows
  `security.rate_limit.trust_proxy_header` and `proxy_hops` (set them behind a
  proxy, or every client shares the proxy's bucket). Without it, `web` counts
  by the connection address and trusts no header.
- The limit shows in Graft Docs (`behaviour.rate_limit` in `graft.api.json`)
  and `RATE_LIMITED` is added to the endpoint's declared errors.
- Limits are **per instance**: three replicas allow three times as much. The
  service-wide `security.rate_limit` still applies on top.
- `Handle` option: `web.RateLimit(web.PerMinute(60))`.
