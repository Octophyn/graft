# Audit events and brute-force lockout

A stream of security events (logins, denials, rate limits) for your audit log, and lockout of guessable credentials after repeated failures. Experimental.

## Audit events

Every denial the guard makes (`authentication_failed`, `unauthenticated`,
`forbidden`, `policy_denied`, `rate_limited`, `csrf_rejected`,
`locked_out`...) is a structured `security.AuditEvent`: type, subject, source,
tenant, remote IP, method, path, endpoint, request and trace ids, and a reason
that is never sent to the client. Each is logged, and given to your sinks:

```go
security.Module(security.WithAuditSink(security.AuditSinkFunc(func(ctx context.Context, e security.AuditEvent) {
    auditTable.Insert(ctx, e)   // an append-only table, a SIEM, a log pipeline
})))
```

Sinks are called synchronously, so no event is lost; a slow or remote sink
should queue internally. Record what only your code sees through the same
sinks, with the request's facts filled in:

```go
sec.Audit(ctx, r, security.AuditEvent{Type: security.AuditRoleChanged,
    Details: map[string]string{"target": userID, "roles": "admin"}})
sec.Audit(ctx, r, security.AuditEvent{Type: security.AuditLogout})
```

## Brute-force lockout

```yaml
security:
  lockout:
    max_failures: 5        # failed logins of one account within the window
    ip_max_failures: 50    # failed logins from one IP, any account
    window: 15m
    duration: 15m          # the first lock; each further lock doubles it
    max_duration: 24h
```

Around your own login check:

```go
lk := sec.Lockout()
if err := lk.Check(r, in.Email); err != nil {
    return Token{}, err                // 429 LOCKED_OUT with Retry-After
}
user, err := users.Verify(ctx, in.Email, in.Password)
if err != nil {
    lk.Failed(r, in.Email)             // audited as login_failed; may start a lock
    return Token{}, errBadLogin
}
lk.Succeeded(r, in.Email)              // audited as login_succeeded
```

- An account is locked after `max_failures` within the window, from any IP; an
  IP after `ip_max_failures` across accounts (a password spray). A success
  resets the account, not the IP. Locks double each time they recur, up to
  `max_duration`. `LOCKED_OUT` does not reveal whether the account exists.
- The guard applies it on its own to credentials that can be guessed: API
  keys, Basic auth (per IP and per user name) and your own authenticators.
  Signed or random tokens (JWT, opaque tokens, sessions, remember-me),
  certificates and gateway headers are not counted: their failures are
  expiry, not guessing, and must not lock out a shared IP. A locked-out IP is
  refused even with the right key; public endpoints still answer it.
- State is in process by default. Share it across instances with
  `security.WithLockoutStore(store)`; any `cache.Store` fits, such as Redis.
  Keys are hashed, so the store holds no account names or IPs.
- The client IP follows `security.rate_limit.trust_proxy_header` and
  `proxy_hops`: set them behind a proxy, or everyone shares the proxy's IP.
- `security.lockout.enabled: false` turns it off.
