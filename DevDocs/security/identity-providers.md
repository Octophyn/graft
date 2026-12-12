# OAuth2 login, passkeys and the authorization server

Ways to sign users in beyond verifying a token: OAuth2 and OpenID Connect login, passkeys, and a minimal authorization server. Each is an optional module under `security/`. **Pre-1.0.**

`security` verifies who a caller is on every request (an `Authenticator`); these modules add ways to *sign in*. All are optional and additive, and their APIs are `Experimental:` unless stated. Everything is replaceable: stores are interfaces with in-memory defaults, and every decision about *your* users goes through a function you supply.

## OAuth2 and OpenID Connect login (`security/oauth2`)

```go
login, err := oauth2.NewLogin(oauth2.LoginConfig{
    Providers: []*oauth2.Provider{oauth2.Google(id, secret), oauth2.GitHub(id2, secret2), oauth2.OIDC("corp", "https://sso.corp", id3, secret3)},
    BaseURL: "https://app.example.com", StateKey: key32, // same on every replica
    Establisher: est, Mapper: mapper,
})
// GET /oauth2/login/google?return_to=/dashboard  ->  provider  ->  GET /oauth2/callback/google
```

Authorization code with PKCE (S256), `state` and `nonce` in a signed single-use cookie, ID-token signature/issuer/audience/nonce verified, `return_to` limited to relative paths and `AllowedRedirects`. Register `BaseURL + /oauth2/callback/{name}` with the provider.

Client side: `oauth2.ClientCredentials(cfg)` / `oauth2.RefreshToken(cfg, tok)` return a cached `TokenSource`; `oauth2.Transport(src, nil)` is an `http.RoundTripper` that attaches the token.

## Passkeys (`security/webauthn`)

`webauthn.New(webauthn.Config{RPID: "example.com", Origins: []string{"https://app.example.com"}, StateKey: key32, Store: store, Establisher: est})`. A signed-in user calls `POST /webauthn/register/begin|finish`; anyone signs in with `POST /webauthn/login/begin|finish` (discoverable credentials, no username). A replayed assertion (sign counter not increasing) is refused. Provide a `webauthn.Store` backed by your database; `MemoryStore` is for tests.

## Authorization server (`security/authserver`)

A minimal OAuth 2.0 / OIDC server: authorization code (PKCE required), client credentials, rotating refresh tokens (reuse revokes the family), `/introspect`, `/revoke`, `/jwks.json`, discovery. You provide the clients (`StaticClients` or your `ClientStore`), a way to know the signed-in user (`authserver.SessionLogin(sessions, "/login")`), and optionally a consent step. Other services verify its ES256 access tokens with `security.jwt.jwks_url`. Access tokens cannot be revoked before they expire: keep `AccessTTL` short. Not included: dynamic client registration, device flow, implicit and password grants.

## Not provided

Form login pages, method-level authorization (`@PreAuthorize`), a user-details service, SAML, LDAP: out of scope by decision.
