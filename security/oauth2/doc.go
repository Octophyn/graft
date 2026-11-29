// Package oauth2 adds OAuth 2.0 and OpenID Connect to Graft's security module:
// a login flow for "Sign in with Google/Microsoft/GitHub/any OIDC provider"
// (authorization code with PKCE, state and nonce) and an OAuth 2.0 client
// (client-credentials and refresh-token sources, and an http.RoundTripper that
// attaches the access token).
//
// The login flow implements security.Flow: give it an Establisher (a session or
// a token) and an IdentityMapper (where your application finds or creates the
// local user), and register it with security.WithFlows.
//
// This module is pre-1.0: its API may change in a minor release.
package oauth2
