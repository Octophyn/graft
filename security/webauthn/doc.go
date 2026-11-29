// Package webauthn adds passkey (WebAuthn) sign-in to Graft's security module:
// a signed-in user registers a passkey, and later signs in with it, with no
// password and no username typed (discoverable credentials).
//
// It implements security.Flow on top of github.com/go-webauthn/webauthn, which
// performs the protocol checks. You provide a Store for accounts and
// credentials (a memory one is included), an Establisher (a session or a
// token), and the relying-party identity.
//
// This module is pre-1.0: its API may change in a minor release.
package webauthn
