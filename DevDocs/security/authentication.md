# Authentication

Who the caller is: the authenticators `security` provides (JWT, OIDC, API keys, basic, sessions), how sources and grants combine, and how to issue tokens from a password login.

## Styles of authentication

| Style | How |
|---|---|
| **Shared-secret JWT** (services, simple apps) | `security.jwt.secret`; mint with `sec.Issuer(ttl)` |
| **Identity provider** (Keycloak, Auth0, Entra...) | `jwt.jwks_url`/`oidc.issuer` + `audience`; keys cached and refreshed on rotation |
| **API keys** (machine clients) | `security.WithSource("apikey", security.APIKeys("X-API-Key", keys), grants)` |
| **HTTP Basic** | `security.Basic(func(ctx, user, pass) (graft.Identity, error))` |
| **Custom** | implement `security.Authenticator` (`Authenticate(r) (id, ok, err)`: `ok=false` tries the next one, an error rejects with 401), or use `security.AuthenticatorFunc` |

```go
security.Module(
	security.WithSource("apikey", security.APIKeys("X-API-Key", map[string]graft.Identity{
		"svc-key-0123456789abcdef": {Subject: "reporting"},
	}), nil),                                       // nil: keep the roles/scopes the authenticator set
	security.WithSource("legacy", security.AuthenticatorFunc(func(r *http.Request) (graft.Identity, bool, error) { /* custom */ }), nil),
)
```

`security.WithAuthenticators(...)` still works but registers unnamed sources,
which an endpoint cannot select with `Via`.

`APIKeys` refuses keys shorter than 16 characters (panics at startup).

### Sources and grants: who the caller is vs what they may do

A **source** is a named authenticator. The built-in JWT verifier (`jwt.secret`,
`jwks_url` or `oidc.issuer`) is the source `jwt`; you add others with
`WithSource(name, authenticator, grants)`. The caller's `Identity.Source` says
which one matched. Each source has its own **grant resolver**, which says what
the caller holds, so the authenticator and the permission data stay decoupled:

```go
type GrantResolver interface {
	Grants(ctx context.Context, id graft.Identity) (security.Grants, error) // Grants{Roles, Scopes}
}

security.Module(
	security.WithCatalog(cat),
	// the key only identifies the client; its permissions come from your database
	security.WithSource("apikey", security.APIKeys("X-API-Key", keys),
		security.GrantsFunc(func(ctx context.Context, id graft.Identity) (security.Grants, error) {
			return loadClientGrants(ctx, id.Subject)
		})),
	// the token only says who the caller is; do not trust its role claims
	security.WithJWTGrants(security.GrantsFunc(loadUserGrants)),
	security.WithDefaultSources("jwt"), // endpoints without Via accept only these
)
```

- Without a resolver a source keeps the roles and scopes its authenticator
  produced (for JWT: the `roles_claim`/`scopes_claim` claims). When a resolver
  is set, its answer **replaces** them, so token claims no longer count.
  `security.GrantsFromClaims(rolesClaim, scopesClaim)` reads claims by path.
- Results are cached per `(source, subject)` for 30s (`WithGrantsTTL`; zero
  disables), concurrent requests for one caller share a single lookup, and
  errors are never cached. When a caller's roles change, drop the entry early
  with `sec.InvalidateGrants(source, subject)` or `sec.InvalidateAllGrants()`.
- A resolver error is a **503** `PERMISSIONS_UNAVAILABLE` on a protected
  endpoint (the caller may well be allowed, so not a 403); an open endpoint
  still answers, with nothing granted.
- The order of checks is: authenticate (401), allowed source (403), resolve
  grants (503), then roles and scopes (403), then the `Policy`.
- A caller authenticated by a source the endpoint does not allow gets 403, and
  the audit log records `source_not_allowed` with the reason (never sent to the
  client). An endpoint without `Via` accepts `WithDefaultSources`, or every
  source if that is not set. A group's `Via` is inherited by endpoints that
  declare their own `Auth`.

## Password login and token issuing

```go
graft.Invoke(func(r *web.Router, sec *security.Security) error {
	issuer, err := sec.Issuer(time.Hour)
	if err != nil { return err }
	var hasher security.Hasher                       // PBKDF2-HMAC-SHA256, self-describing hashes
	web.Post(r, "/auth/token", web.Handle(func(ctx context.Context, in LoginReq) (TokenRes, error) {
		ok, needsRehash, _ := hasher.Verify(in.Body.Value.Password, storedHash)
		if !ok { return TokenRes{}, errInvalidLogin }
		tok, exp, err := issuer.Issue(user, roles, scopes, nil)
		return TokenRes{Token: tok, Expires: exp}, err
	}, web.Name("auth.token"), web.Public()))
	return nil
})
```

Verify a password against a dummy hash for unknown users so timing does not
reveal which usernames exist (see `e2e/security.go`).

## Two extension points

| | Runs | Examples |
|---|---|---|
| `security.Authenticator` | on every request | JWT, API key, Basic, session, remember-me, client certificate, pre-authenticated, introspection |
| `security.Flow` | mounts its own routes; signs a user in once | OAuth2/OIDC login, magic link, passkeys, the authorization server |

A flow ends in an `Establisher` (what the client keeps) and asks an `IdentityMapper` (who the user is locally):

```go
est := security.SessionEstablisher(sessions)               // or TokenEstablisher(issuer), or your own EstablisherFunc
mapper := func(ctx context.Context, p security.Principal) (graft.Identity, error) {
    u, err := users.FindOrCreate(ctx, p.Provider, p.Subject, p.Email) // your table; return an error to refuse
    return graft.Identity{Subject: u.ID, Roles: u.Roles}, err
}
security.Module(security.WithFlows(flowA, flowB))
```

The mapper replaces Spring's `UserDetailsService`. Flow routes run without the access guard (they are how a caller becomes authenticated) and do their own checks. Put `security.rate_limit.enabled: true` in front of them.

## Authenticators

```go
a, err := security.PreAuthenticated(security.PreAuthConfig{TrustedProxies: []string{"10.0.0.0/8"}, RolesHeader: "X-Roles"})
a, err := security.ClientCert(security.ClientCertConfig{})            // tls.Config must verify client certificates
a, err := security.ClientCert(security.ClientCertConfig{Header: "X-Client-Cert", TrustedProxies: ..., Roots: pool}) // behind a TLS-terminating proxy
a, err := security.Introspection(security.IntrospectionConfig{URL: "https://idp/introspect", ClientID: "svc", ClientSecret: s, SkipJWTShaped: true})
```

Each returns an error for a configuration it cannot use (a trusted range of `0.0.0.0/0` is one). The gateway in front of `PreAuthenticated` must overwrite the identity headers on every request.

Register with `security.WithSource("name", auth, grants)` (named, so an endpoint can say `.Via("name")`) or `WithAuthenticators`. Credentials that are present but invalid are always a 401, never "anonymous"; a pre-authentication or certificate header from an untrusted peer counts as invalid credentials. When the credentials cannot be checked at all (the session store, an API-key database or the identity provider is down) the answer is a 503 `AUTHENTICATION_UNAVAILABLE`, so clients retry instead of discarding a good login: a custom authenticator says so by returning `security.Unavailable(err)`.

**Grants** (`WithSource(name, auth, grants)`, `WithJWTGrants`) are cached for `WithGrantsTTL` (30s) per source, subject *and credential*: two tokens of one user that carry different claims are resolved separately, so a down-scoped token never borrows a broader one's grants. `GrantsFromClaims` is not cached at all. `sec.InvalidateGrants(source, subject)` drops every cached credential of that user.

**Remember-me** (`security.remember_me.enabled: true`, `security.WithRememberMe(load, store)`): at login, when the box was ticked, `cookie, err := sec.RememberMe().Remember(ctx, id)` and send the cookie (`web.WithCookie`); at logout `sec.RememberMe().Forget(ctx)` ends this browser's remembered login and returns the clearing cookie (`ForgetAll(ctx, subject)` ends every browser's). The cookie is `SameSite=Strict`; the secret rotates after `rotate_after` (the old one stays valid for `grace`), and a stale secret used after that revokes every remembered login of that user. Parallel requests that find the secret due are safe: the store's `Rotate` is a compare-and-swap, so exactly one rotates. Unsafe methods need a same-origin `Origin` header. `load` turns a subject back into an identity with current roles; return `security.ErrIdentityGone` for a deleted or disabled user (the remembered login ends, 401). Any other error is an outage (503) and the remembered login survives it. `e2e/browser.go` is a complete login, CSRF and logout sample.

**Stores.** Sessions, remembered logins and magic-link tokens live in the stores you pass (`WithSessionStore`, `WithRememberMe`, `MagicLinkConfig.Store`; the defaults are in memory, one replica only). Check your implementation with `security/storetest` (`storetest.SessionStore(t, newStore)`, `storetest.RememberStore`, `storetest.OneTimeStore`): it tests the round trips and expiry and that `Touch`, `Rotate` and `Consume` are atomic. `integration/securitystores_test.go` has SQL implementations for Postgres and MySQL that pass it.

**Sessions:** `security.session.max_sessions: 3` ends the oldest session on a fourth login; `sessions.EndAll(ctx, subject)` logs a user out everywhere. The store must implement `SubjectSessionStore` (the memory one does).

**Magic link:** `security.NewMagicLink(security.MagicLinkConfig{BaseURL: ..., Sender: yourMailer, Establisher: est})`. `POST /magic/request` always answers 202 before it looks at the address (the `Allow` check and the mail are sent in the background, so neither the answer nor its timing reveals an account), links are single-use and stored as digests, a GET on the link only shows a confirmation button, so mail scanners cannot spend it, and `POST /magic/verify` from a foreign origin is refused (login CSRF; `TrustedOrigins` for a front end elsewhere).

**Passwords:** `security.NewDelegatingEncoder(primary, legacy...)` verifies old hashes and reports `needsRehash`, so you can move from PBKDF2 to bcrypt/Argon2id (`security/passwordx`) as users log in.
