# Browser sessions and CSRF

Cookie sessions for browser applications, with CSRF protection bound to the session and an Origin check. Experimental.

For server-rendered or SPA front ends that use cookies instead of bearer tokens. Turn on with `security.session.enabled: true`:

```yaml
security:
  session:
    enabled: true
    idle_timeout: 30m        # unused this long -> ended
    absolute_timeout: 12h    # ended this long after login, however active
    same_site: lax           # lax | strict | none
    secure: true             # Secure cookie; false only for plain-HTTP development
    csrf: true
    trusted_origins: [https://app.example.com]   # front ends on another host
```

A login endpoint that has verified credentials calls `Sessions.Start` and sends the cookie it returns; the session becomes the authentication source `"session"`:

```go
func Login(sessions *security.Sessions) func(ctx context.Context, in LoginReq) (web.Decorated[LoginRes], error) {
	return func(ctx context.Context, in LoginReq) (web.Decorated[LoginRes], error) {
		user, err := verify(in)                      // your password check (security.Hasher{}.Verify)
		if err != nil { return web.Decorated[LoginRes]{}, err }
		cookie, csrf, err := sessions.Start(ctx, graft.Identity{Subject: user.ID, Roles: user.Roles})
		return web.WithCookie(LoginRes{CSRF: csrf}, cookie), err
	}
}
// logout: cookie, _ := sessions.End(ctx);  re-issue the token after a reload: sessions.CSRFToken(ctx)
```

What it does for you: the cookie is an opaque 256-bit random value (default name `__Host-graft_session`: `HttpOnly`, `Secure`, `Path=/`, no `Domain`, `SameSite=Lax`); the store only ever sees its SHA-256 digest, so a leaked store cannot be replayed; `Start` always issues a new identifier and retires the caller's old session (fixation); idle and absolute timeouts are enforced server-side; a missing, stale or forged cookie is anonymous (a public page still loads, a protected one is 401).

**CSRF.** For POST, PUT, PATCH and DELETE requests authenticated by the session cookie, the `X-CSRF-Token` header must equal the session's token (constant-time compare), and an `Origin` (or, without one, `Referer`) must be this service or a trusted origin. Failure is `403 CSRF_FAILED`, audited as `csrf_rejected`, with the reason only in the log. Bearer-token and API-key requests are exempt (browsers do not attach those on their own). Even the login endpoint requires the token when a session cookie is present (login CSRF).

Limits: the default store is in memory (one replica; lost on restart): pass `security.WithSessionStore(store)` with a shared implementation of the three-method `SessionStore` interface (Redis, a database). There is no "end all sessions of a user" yet. `graft doctor --profile prod` flags `secure: false`, `csrf: false`, `same_site: none` and the in-memory store.
