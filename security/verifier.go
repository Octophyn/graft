package security

import (
	"context"
	"errors"
	"net/http"
)

// TokenVerifier verifies a signed JWT against a JWKS (or a shared secret) and
// returns its claims. It is what the built-in "jwt" source uses; login flows
// use it to validate the ID tokens a provider returns.
type TokenVerifier struct{ v *jwtVerifier }

// NewTokenVerifier builds a verifier from the same settings as security.jwt
// (JWKSURL, Issuer, Audience, Algorithms, Leeway ...). Audience is required with
// a JWKS unless AllowAnyAudience is set. client may be nil.
func NewTokenVerifier(cfg JWTConfig, client *http.Client) (*TokenVerifier, error) {
	if cfg.Leeway == 0 {
		cfg.Leeway = 30e9
	}
	v, _, err := buildVerifier(Config{JWT: cfg}, client)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, errors.New("security: a token verifier needs jwt.secret or jwt.jwks_url")
	}
	return &TokenVerifier{v}, nil
}

// Verify checks the signature, expiry, issuer and audience and returns the claims.
func (t *TokenVerifier) Verify(ctx context.Context, token string) (map[string]any, error) {
	return t.v.verify(ctx, token)
}
