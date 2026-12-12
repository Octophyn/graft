# Security model

What Graft protects by default, what has been verified and how, and the limits to plan for before you put a service in front of sensitive data.

## Secure by default

- **Deny by default.** `security.default_access` is `authenticated`: an endpoint without `Auth` or `Public` needs a signed-in caller. An endpoint that declares `Auth` while no security module is installed fails closed (`503 AUTH_NOT_CONFIGURED`), at startup and at request time.
- **Production profile by default.** An application started without `GRAFT_PROFILE` runs as `prod`: no development tools, JSON logs, sensitive management endpoints closed without a token.
- **Credentials that are present but invalid** are a 401 even on public endpoints.
- **Errors never leak internals.** An error that is not an `*errs.Error` becomes `500 INTERNAL` with a generic message; panics are recovered the same way; no stack traces reach clients.
- **Secrets stay secret.** Values marked `secret` or read from a secret manager are masked everywhere (errors, logs, `graft config show`, the actuator), including in validation errors.
- **Bounded input.** Body, header, message and token sizes are capped; WebSocket buffers grow with the bytes received; the request binder, the query parser, JWT verification, WebSocket framing, MessagePack, Avro and configuration binding are fuzzed.

## What has been verified

- **JWT:** an algorithm allowlist, `alg: none` refused, HS/RS key confusion refused, `crit` headers, constant-time signature comparison, issuer pinning (and the OIDC discovery mix-up check), audience matching (`jwt.audience` is required for JWKS and OIDC sources), a 16 KiB token cap, a 2048-bit RSA minimum.
- **Key fetching:** unknown key ids refresh at a bounded rate behind one shared fetch; responses are capped; an outage of the provider keeps serving known keys.
- **Passwords:** PBKDF2-SHA256 at 600,000 iterations in `security` (bcrypt and Argon2id in `security/passwordx`), per-hash salt, constant-time comparison.
- **API keys:** held as SHA-256 digests, at least 16 characters.
- **Rate limiting behind proxies:** the client is the address your nearest trusted proxy added (`proxy_hops` from the right); IPv6 clients count per /64.
- **Outbound requests:** a client with `block_private_networks` refuses private, link-local, metadata and reserved ranges (including IPv4 embedded in IPv6) and does not use a proxy, which would bypass the check.
- **Tenancy:** a caller bound to a tenant cannot name another; the repository's tenant filter fails closed without a tenant. Each check is mutation-tested.
- **SQL:** the repository quotes identifiers and uses placeholders for values; sort keys are allow-listed.
- **WebSocket:** origin check, masking, reserved bits, control frames, UTF-8, size limits, close codes and write timeouts; the implementation passes the Autobahn test suite.
- **Dependencies:** `govulncheck` runs over every module on every change and weekly.

The review was done by the framework's author, not by an independent party.

## Limits to plan for

- **No independent review yet.** The parts reviewed least are the payload handling of `messaging`, `jobs` and `outbox`, the TLS and SASL settings of the Kafka, NATS and Redis drivers, and `cache/redis`. Review them before relying on them for sensitive data.
- **TLS is expected to end at a proxy.** The HTTP server can serve TLS, but HSTS is off by default (`server.hsts`).
- **Rate limits are per instance**, and past 100,000 distinct clients in a window new clients share one bucket (bounded memory over perfect fairness).
- **Request paths are logged.** Keep secrets (reset tokens, keys) out of paths; query strings are not logged.
- **`/metrics` is open on the application's listener** unless you move the actuator to a private port.
- **CSRF origin check** compares host and port, not scheme; the token must still match and `Secure` cookies are not sent over plain HTTP.

## Reporting a vulnerability

Report privately, never in a public issue: see the [security policy](../../SECURITY.md).
