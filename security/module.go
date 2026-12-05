// Package security adds authentication, authorisation and request hardening to
// a Graft application: JWT (HS/RS/ES/EdDSA, JWKS, OIDC discovery), API keys
// and Basic auth; enforcement of the Auth declared on web endpoints; password
// hashing; CORS and rate limiting. Standard library only.
package security

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

// ModuleOption customises Module.
type ModuleOption func(*moduleOpts)

type moduleOpts struct {
	sources        []source
	jwtGrants      GrantResolver
	defaultSources []string
	catalog        Catalog
	grantsTTL      time.Duration
	policy         Policy
	client         *http.Client
	sessionStore   SessionStore
	flows          []Flow
	rememberLoad   func(context.Context, string) (graft.Identity, error)
	rememberStore  RememberStore
	auditSinks     []AuditSink
	lockoutStore   LockoutStore
}

// WithAuthenticators adds authenticators (APIKeys, Basic, your own), tried
// after the configured JWT verifier. They have no name, so an endpoint cannot
// restrict itself to them with Via; use WithSource for that.
func WithAuthenticators(a ...Authenticator) ModuleOption {
	return func(o *moduleOpts) {
		for _, x := range a {
			o.sources = append(o.sources, source{auth: x})
		}
	}
}

// WithSource adds a named authenticator, tried after the configured JWT
// verifier. The name is what endpoints use to allow or restrict it
// (web.Scopes(...).Via("apikey")) and is reported as Identity.Source. grants
// says what the source's callers hold (a database lookup, a provider call); nil
// keeps the roles and scopes the authenticator itself produced.
func WithSource(name string, a Authenticator, grants GrantResolver) ModuleOption {
	return func(o *moduleOpts) { o.sources = append(o.sources, source{name: name, auth: a, grants: grants}) }
}

// WithJWTGrants sets the resolver for the built-in "jwt" source (security.jwt,
// JWKS or OIDC), for applications where the token only identifies the caller
// and permissions come from elsewhere. Without it, grants come from the token's
// claims.
func WithJWTGrants(grants GrantResolver) ModuleOption {
	return func(o *moduleOpts) { o.jwtGrants = grants }
}

// WithDefaultSources names the sources that may call endpoints which do not
// restrict themselves with Via. Without it every source is allowed.
func WithDefaultSources(names ...string) ModuleOption {
	return func(o *moduleOpts) { o.defaultSources = append(o.defaultSources, names...) }
}

// WithCatalog registers the roles and permissions the application defines.
// Startup then fails if an endpoint declares a role or scope that is not in it,
// and scopes and roles stop standing in for each other. Without a catalog the
// declarations are not validated.
func WithCatalog(c Catalog) ModuleOption { return func(o *moduleOpts) { o.catalog = c } }

// WithGrantsTTL sets how long resolved grants are cached per caller (default
// 30s); zero or less disables the cache. InvalidateGrants drops entries early.
func WithGrantsTTL(d time.Duration) ModuleOption { return func(o *moduleOpts) { o.grantsTTL = d } }

// WithPolicy adds an extra authorisation check (see Policy).
func WithPolicy(p Policy) ModuleOption { return func(o *moduleOpts) { o.policy = p } }

// WithRememberMe supplies what remember-me needs when security.remember_me.enabled
// is on: load turns a remembered subject into an identity with current roles
// (return ErrIdentityGone for a disabled or deleted user), and store keeps the
// tokens (nil means in memory; use a shared store with several replicas). The
// module registers the "remember" source and its cookie-rotation middleware.
func WithRememberMe(load func(ctx context.Context, subject string) (graft.Identity, error), store RememberStore) ModuleOption {
	return func(o *moduleOpts) { o.rememberLoad, o.rememberStore = load, store }
}

// WithSessionStore sets where sessions are kept when security.session.enabled
// is on (default: in memory, one replica only).
func WithSessionStore(s SessionStore) ModuleOption { return func(o *moduleOpts) { o.sessionStore = s } }

// WithHTTPClient sets the client used for JWKS and OIDC discovery (timeouts,
// proxies, custom CAs).
func WithHTTPClient(c *http.Client) ModuleOption { return func(o *moduleOpts) { o.client = c } }

// Module provides Config (section "security") and the *Security component,
// which installs the access guard, CORS and rate limiting on the router.
func Module(opts ...ModuleOption) graft.Module {
	return graft.NewModule("security",
		graft.ProvideConfig[Config]("security"),
		graft.Provide(func(cfg Config, raw *config.Config, log *slog.Logger, router *web.Router) (*Security, error) {
			s, err := New(cfg, log, router, opts...)
			if err != nil {
				return nil, err
			}
			s.followRotation(raw)
			return s, nil
		}),
		// *Sessions is injectable when security.session.enabled is on.
		graft.When(graft.Property("security.session.enabled", "true"),
			graft.Provide(func(s *Security) *Sessions { return s.Sessions() })),
	)
}

// Security is the component that owns the verifiers and installs the guard.
type Security struct {
	cfg     Config
	log     *slog.Logger
	jwks    *jwksSource
	guard   *guard
	router  *web.Router
	catalog Catalog

	sessions *Sessions
	remember *RememberMe
	auditor  *auditor
	lockout  *Lockout
	hmac     *hmacKeys // jwt.secret, when HMAC tokens are configured
}

// RememberMe returns the remember-me manager, or nil when security.remember_me.enabled
// is off.
func (s *Security) RememberMe() *RememberMe { return s.remember }

// Sessions returns the session manager, or nil when security.session.enabled is
// off.
func (s *Security) Sessions() *Sessions { return s.sessions }

// New builds the security component and installs it on router. Module calls
// it; use it directly only in tests.
//
// Experimental: the parameters follow what the module wires together and may change in a minor release; use Module.
func New(cfg Config, log *slog.Logger, router *web.Router, opts ...ModuleOption) (*Security, error) {
	o := moduleOpts{grantsTTL: 30 * time.Second}
	for _, opt := range opts {
		opt(&o)
	}
	s := &Security{cfg: cfg, log: log, router: router, catalog: o.catalog}
	client := o.client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}

	var chain []source
	if v, jwks, err := buildVerifier(cfg, client); err != nil {
		return nil, err
	} else if v != nil {
		s.jwks = jwks
		s.hmac, _ = v.keys.(*hmacKeys)
		chain = append(chain, source{name: "jwt", grants: o.jwtGrants,
			auth: &jwtAuthenticator{v: v, rolesClaim: cfg.JWT.RolesClaim, scopesClaim: cfg.JWT.ScopesClaim}})
	}
	if cfg.Session.Enabled {
		sess, err := NewSessions(cfg.Session, o.sessionStore, log)
		if err != nil {
			return nil, err
		}
		s.sessions = sess
		chain = append(chain, source{name: "session", auth: sess.Authenticator()})
	}
	if cfg.RememberMe.Enabled {
		rm, err := NewRememberMe(cfg.RememberMe, o.rememberStore, o.rememberLoad, log)
		if err != nil {
			return nil, err
		}
		s.remember = rm
		router.Use(rm.Middleware())
		chain = append(chain, source{name: "remember", auth: rm.Authenticator()})
	}
	chain = append(chain, o.sources...)
	seen := map[string]bool{}
	for _, src := range chain {
		if src.name == "" {
			continue
		}
		if !sourceRE.MatchString(src.name) {
			return nil, fmt.Errorf("security: source name %q is invalid (letters, digits, '_', '-', '.')", src.name)
		}
		if seen[src.name] {
			return nil, fmt.Errorf("security: source %q is registered twice (\"jwt\" is the built-in verifier)", src.name)
		}
		seen[src.name] = true
	}
	if len(chain) == 0 {
		log.Warn("security: no authenticators configured (set security.jwt.secret, jwks_url or oidc.issuer, or pass WithAuthenticators); protected endpoints will reject every request")
	}
	s.guard = &guard{sources: chain, defaultSources: o.defaultSources, strict: o.catalog != nil, cache: newGrantCache(o.grantsTTL),
		defaultAccess: cfg.DefaultAccess, policy: o.policy, log: log.With("component", "security"),
		trustProxy: cfg.RateLimit.TrustProxyHeader, proxyHops: cfg.RateLimit.ProxyHops}
	s.auditor = &auditor{log: log.With("component", "security"), sinks: o.auditSinks,
		trustProxy: cfg.RateLimit.TrustProxyHeader, proxyHops: cfg.RateLimit.ProxyHops}
	s.lockout = newLockout(cfg.Lockout, o.lockoutStore, s.auditor)
	s.guard.auditor, s.guard.lockout = s.auditor, s.lockout
	for i := range s.guard.sources {
		s.guard.sources[i].guessable = guessable(s.guard.sources[i])
	}
	router.SetGuard(s.guard)

	cors, err := CORS(cfg.CORS)
	if err != nil {
		return nil, err
	}
	if cors != nil {
		router.Use(cors)
	}
	if cfg.RateLimit.Enabled {
		router.Use(RateLimit(cfg.RateLimit))
	}
	if err := s.mountFlows(o.flows); err != nil {
		return nil, err
	}
	return s, nil
}

// buildVerifier configures JWT verification from config, or returns nil when
// no JWT source is configured.
func buildVerifier(cfg Config, client *http.Client) (*jwtVerifier, *jwksSource, error) {
	j := cfg.JWT
	hasSecret, hasJWKS, hasOIDC := j.Secret != "", j.JWKSURL != "", cfg.OIDC.Issuer != ""
	if !hasSecret && !hasJWKS && !hasOIDC {
		return nil, nil, nil
	}
	if hasJWKS && hasOIDC {
		return nil, nil, fmt.Errorf("security: set either jwt.jwks_url or oidc.issuer, not both")
	}
	if (hasJWKS || hasOIDC) && hasSecret {
		return nil, nil, fmt.Errorf("security: jwt.secret (HMAC) cannot be combined with a JWKS/OIDC source; the algorithm families must not be mixed")
	}
	v := &jwtVerifier{
		algs: map[string]bool{}, issuer: j.Issuer, audience: j.Audience, leeway: j.Leeway,
		requireExpiry: j.RequireExpiry, now: time.Now,
	}
	var jwks *jwksSource
	switch {
	case hasSecret:
		v.keys = &hmacKeys{cur: []byte(j.Secret), now: time.Now}
		for _, a := range []string{"HS256", "HS384", "HS512"} {
			v.algs[a] = true
		}
	default:
		url := j.JWKSURL
		resolve := func(context.Context) (string, error) { return url, nil }
		if hasOIDC {
			v.issuer = cfg.OIDC.Issuer
			resolve = discover(client, cfg.OIDC.Issuer)
			if !j.AllowInsecureJWKS && !isHTTPS(cfg.OIDC.Issuer) {
				return nil, nil, fmt.Errorf("security: oidc.issuer must be https:// (set jwt.allow_insecure_jwks only for local development)")
			}
		} else if !j.AllowInsecureJWKS && !isHTTPS(url) {
			return nil, nil, fmt.Errorf("security: jwt.jwks_url must be https:// (set jwt.allow_insecure_jwks only for local development)")
		}
		jwks = newJWKS(resolve, client)
		v.keys = jwks
		for _, a := range []string{"RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA"} {
			v.algs[a] = true
		}
	}
	if len(j.Algorithms) > 0 { // narrow, never widen: only algorithms valid for the key source
		narrowed := map[string]bool{}
		for _, a := range j.Algorithms {
			if !v.algs[a] {
				return nil, nil, fmt.Errorf("security: jwt.algorithms contains %q, which is not valid for the configured key source", a)
			}
			narrowed[a] = true
		}
		v.algs = narrowed
	}
	if jwks != nil && len(j.Audience) == 0 && !j.AllowAnyAudience {
		return nil, nil, fmt.Errorf("security: jwt.audience is required with a JWKS/OIDC source: without it a token the provider issued to a different application is accepted here too (set jwt.allow_any_audience only if that is really what you want)")
	}
	return v, jwks, nil
}

func isHTTPS(u string) bool { return len(u) > 8 && u[:8] == "https://" }

// Start validates the access declared on every route against the catalog and
// the registered sources (a mistake stops startup), then prefetches the signing keys so the first request is fast and
// misconfiguration shows up in the log at startup. An unreachable provider
// does not stop startup: keys are fetched again when the first token arrives.
func (s *Security) Start(ctx context.Context) error {
	// Every route is registered by now: reject declarations naming a role,
	// scope or source that does not exist.
	if err := s.validate(ctx); err != nil {
		return err
	}
	if s.jwks == nil {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.jwks.prefetch(pctx); err != nil {
		s.log.Warn("security: could not prefetch signing keys; will retry on demand", "error", err)
		return nil
	}
	s.log.Info("security: signing keys loaded", "keys", len(s.jwks.keys))
	return nil
}

// Issuer returns an HS256 token issuer using the configured jwt.secret,
// issuer and first audience.
func (s *Security) Issuer(ttl time.Duration) (*Issuer, error) {
	aud := ""
	if len(s.cfg.JWT.Audience) > 0 {
		aud = s.cfg.JWT.Audience[0]
	}
	iss, err := NewIssuer(s.cfg.JWT.Secret, s.cfg.JWT.Issuer, aud, ttl)
	if err == nil && s.hmac != nil {
		iss.current = s.hmac.current // signs with the secret in force, also after a rotation
	}
	return iss, err
}

// followRotation switches to a rotated jwt.secret (a secret reference whose
// value changed), accepting the previous one for the rotation grace.
func (s *Security) followRotation(raw *config.Config) {
	if s.hmac == nil || raw == nil {
		return
	}
	raw.OnSecretRotation(func(r config.SecretRotation) {
		cfg, err := config.Bind[Config](raw, "security")
		if err != nil {
			s.log.Error("security: rotated settings rejected; keeping the current JWT secret", "error", err)
			return
		}
		if cfg.JWT.Secret == "" || cfg.JWT.Secret == string(s.hmac.current()) {
			return
		}
		s.hmac.rotate([]byte(cfg.JWT.Secret), r.Grace)
		s.log.Info("security: JWT secret rotated; tokens signed with the previous one are accepted until the grace ends", "grace", r.Grace)
	})
}

// InvalidateGrants drops the cached grants of one caller, for when their roles
// or permissions have just changed. source is the name given to WithSource
// ("jwt" for the built-in verifier) and subject is Identity.Subject.
func (s *Security) InvalidateGrants(source, subject string) {
	s.guard.cache.invalidate(grantKey(source, subject))
}

// InvalidateAllGrants drops every cached grant.
func (s *Security) InvalidateAllGrants() { s.guard.cache.invalidateAll() }
