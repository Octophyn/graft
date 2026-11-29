// Package authserver is a small OAuth 2.0 / OpenID Connect authorization server
// for Graft applications that need to issue tokens themselves: the
// authorization-code grant with mandatory PKCE, client credentials and rotating
// refresh tokens, with token introspection, revocation, a JWKS and discovery
// documents. It is deliberately minimal: no dynamic client registration, no
// device flow, no implicit or password grants.
//
// It implements security.Flow. It does not draw a login page: you tell it who
// the signed-in user is (see Config.Authenticate and SessionLogin).
//
// Access tokens are ES256 JWTs that other services verify with security.jwt
// (jwks_url pointing at {Path}/jwks.json). They are not revocable before they
// expire, so keep AccessTTL short; refresh tokens are opaque, stored as digests,
// rotated on every use, and a reused one revokes its whole family.
//
// This module is pre-1.0: its API may change in a minor release.
package authserver
