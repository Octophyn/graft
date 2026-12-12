package security

import "time"

// Config is the "security" configuration section.
//
//	security:
//	  default_access: authenticated      # endpoints need a login unless Public: true
//	  jwt:
//	    secret: ${...}                   # HS256/384/512 shared secret (min 32 chars)
//	    # or verify tokens from an identity provider:
//	    jwks_url: https://idp/.well-known/jwks.json
//	    issuer: https://idp/
//	    audience: [my-api]
//	  oidc:
//	    issuer: https://idp/             # JWKS found by OIDC discovery
//	  cors:
//	    allowed_origins: [https://app.example.com]
//	  rate_limit:
//	    enabled: true
type Config struct {
	// DefaultAccess is what an endpoint without an Auth declaration gets:
	// "authenticated" (the default: any valid login; mark open endpoints with
	// Public: true, so access is deny-by-default) or "public" (open).
	DefaultAccess string `default:"authenticated" validate:"oneof=public authenticated"`

	JWT       JWTConfig
	OIDC      OIDCConfig
	CORS      CORSConfig
	RateLimit RateLimitConfig `config:"rate_limit"`
	Session   SessionConfig
	// RememberMe configures long-lived remember-me cookies (WithRememberMe).
	RememberMe RememberConfig `config:"remember_me"`
	// Lockout is brute-force protection for logins (see Lockout).
	//
	// Experimental: brute-force lockout may change in a minor release.
	Lockout LockoutConfig
}

// JWTConfig configures bearer-token verification.
type JWTConfig struct {
	// Secret verifies HS256/HS384/HS512 tokens (shared with the issuer).
	Secret string `secret:"true" validate:"min=32"`
	// JWKSURL verifies RS*/ES*/EdDSA tokens against a JSON Web Key Set, cached
	// and refreshed when an unknown key id appears (key rotation).
	JWKSURL string `config:"jwks_url"`
	// Issuer, when set, must match the token's iss claim.
	Issuer string
	// Audience, when set, must contain one of the token's aud values. It is
	// required with a JWKS or OIDC source (see AllowAnyAudience).
	Audience []string
	// AllowAnyAudience accepts tokens whatever their audience, for a JWKS/OIDC
	// source. Without an audience check, a token the provider issued to a
	// different application is accepted here too: set jwt.audience instead.
	AllowAnyAudience bool `config:"allow_any_audience"`
	// Algorithms restricts accepted algorithms. Default: HS* for Secret, and
	// RS*/ES*/EdDSA for JWKS. "none" is never accepted.
	Algorithms []string
	// Leeway tolerates clock skew in exp/nbf/iat.
	Leeway time.Duration `default:"30s" validate:"min=0s"`
	// RolesClaim and ScopesClaim name the claims mapped to Identity.Roles and
	// Identity.Scopes. Dotted paths reach nested claims (Keycloak:
	// "realm_access.roles"). The scope claim may be a space-separated string
	// or an array.
	RolesClaim  string `default:"roles"`
	ScopesClaim string `default:"scope"`
	// RequireExpiry rejects tokens without an exp claim.
	RequireExpiry bool `default:"true"`
	// AllowInsecureJWKS permits an http:// JWKS/discovery URL (dev only).
	AllowInsecureJWKS bool `config:"allow_insecure_jwks"`
}

// OIDCConfig enables OpenID Connect discovery.
type OIDCConfig struct {
	// Issuer is the provider URL; Graft reads {issuer}/.well-known/openid-configuration
	// to find the JWKS, and requires tokens' iss to equal it.
	Issuer string
}

// CORSConfig configures cross-origin access. Empty AllowedOrigins disables it.
type CORSConfig struct {
	// AllowedOrigins lists the origins allowed to call cross-origin
	// ("https://app.example.com"); empty disables CORS.
	AllowedOrigins []string `config:"allowed_origins"`
	// AllowedMethods are the methods a cross-origin request may use.
	AllowedMethods []string `config:"allowed_methods" default:"GET,POST,PUT,PATCH,DELETE"`
	// AllowedHeaders are the request headers a cross-origin request may send.
	AllowedHeaders []string `config:"allowed_headers" default:"Authorization,Content-Type,Idempotency-Key,X-Request-ID"`
	// ExposedHeaders are the response headers a browser lets the calling script
	// read.
	ExposedHeaders []string `config:"exposed_headers" default:"X-Request-ID"`
	// AllowCredentials lets cross-origin requests carry cookies and Authorization
	// headers; it requires explicit origins.
	AllowCredentials bool `config:"allow_credentials"`
	// MaxAge is how long a browser may cache a preflight response.
	MaxAge time.Duration `config:"max_age" default:"10m"`
}

// RateLimitConfig configures a per-client-IP token bucket.
type RateLimitConfig struct {
	// Enabled turns on the service-wide rate limit: a token bucket per client,
	// counted per instance.
	Enabled bool
	// RequestsPerSecond is the sustained rate allowed per client (a token bucket
	// per authenticated identity, else per client IP). The limit is per instance.
	RequestsPerSecond float64 `config:"requests_per_second" default:"20" validate:"min=0.001"`
	// Burst is how many requests a client may make at once above the sustained
	// rate.
	Burst int `default:"40" validate:"min=1"`
	// ExemptPaths are never rate limited (health probes and metrics by default).
	ExemptPaths []string `config:"exempt_paths" default:"/healthz,/readyz,/startupz,/metrics"`
	// TrustProxyHeader takes the client IP from X-Forwarded-For instead of the
	// connection. Enable it only when every request really passes through your
	// own proxy; otherwise clients can send the header themselves.
	TrustProxyHeader bool `config:"trust_proxy_header"`
	// ProxyHops is how many of your own proxies sit in front of the service (1
	// for a single load balancer). The client is the X-Forwarded-For entry that
	// many places from the right: the one your nearest proxy added, not the
	// leftmost, which a client controls.
	ProxyHops int `config:"proxy_hops" default:"1" validate:"min=1,max=10"`
}
