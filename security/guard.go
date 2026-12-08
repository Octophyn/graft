package security

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Policy is an extra authorisation check, run after authentication and the
// scope check, for rules that depend on the request (tenant isolation,
// ownership, ABAC). Return an *errs.Error (usually Forbidden) to deny.
type Policy func(r *http.Request, id graft.Identity, a web.Access) error

var (
	errUnauthenticated = errs.Unauthorized("UNAUTHENTICATED", "authentication is required")
	errInvalidCreds    = errs.Unauthorized("INVALID_CREDENTIALS", "the provided credentials are invalid or expired")
	errForbidden       = errs.Forbidden("FORBIDDEN", "you do not have permission to do this")
	// errGrantsUnavailable is a 503, not a 403: the caller may well be allowed.
	errGrantsUnavailable = errs.Unavailable("PERMISSIONS_UNAVAILABLE", "permissions could not be determined; try again shortly")
	// errAuthUnavailable is a 503, not a 401: the credentials may well be good.
	errAuthUnavailable = errs.Unavailable("AUTHENTICATION_UNAVAILABLE", "credentials could not be checked; try again shortly")
)

// unavailableErr marks an authenticator failure that says nothing about the
// credentials: the store or provider that checks them could not be reached.
type unavailableErr struct{ cause error }

func (e unavailableErr) Error() string { return "authentication unavailable: " + e.cause.Error() }
func (e unavailableErr) Unwrap() error { return e.cause }

// Unavailable wraps an Authenticator's error to say the credentials could not
// be checked (a session store, an API-key database or an identity provider is
// unreachable), as opposed to being wrong. The request is answered 503
// AUTHENTICATION_UNAVAILABLE instead of 401, so clients retry rather than
// discard a login that is still good. The cause is logged, never sent.
func Unavailable(cause error) error {
	if cause == nil {
		cause = errors.New("unknown")
	}
	return unavailableErr{cause}
}

// source is a named authenticator with the resolver that says what its callers
// hold. A nil grants keeps the roles and scopes the authenticator produced.
type source struct {
	name      string
	auth      Authenticator
	grants    GrantResolver
	guessable bool // its credentials can be guessed: failures count toward the lockout
}

// guessable reports whether a source's credentials could be found by trying
// (API keys, passwords, the application's own authenticators). Signed or
// random tokens (JWT, opaque tokens, sessions, remember-me), certificates and
// gateway headers are not: their failures are expiry or misconfiguration far
// more often than guessing, and must not lock out a shared IP.
func guessable(s source) bool {
	switch s.auth.(type) {
	case *jwtAuthenticator, *introspector, *clientCert, *preAuth:
		return false
	}
	return s.name != "session" && s.name != "remember"
}

// guard implements web.Guard.
type guard struct {
	sources        []source
	defaultSources []string
	strict         bool // a catalog is registered: scopes and roles are separate namespaces
	cache          *grantCache
	defaultAccess  string
	policy         Policy
	log            *slog.Logger

	// Per-endpoint rate limits (web.Endpoint.RateLimit), and how the client
	// IP is found (security.rate_limit.trust_proxy_header and proxy_hops).
	limiters   sync.Map // *web.RateLimitSpec -> *Limiter
	trustProxy bool
	proxyHops  int

	auditor *auditor
	lockout *Lockout
}

func (g *guard) sourceNames() []string {
	var out []string
	for _, s := range g.sources {
		if s.name != "" {
			out = append(out, s.name)
		}
	}
	return out
}

// Authorize implements web.Guard.
//
// Semantics: an endpoint is protected when it declares Auth, or when the
// application's default access is "authenticated" and the endpoint is not
// Public. Protected endpoints need a valid identity (401 otherwise) that came
// through an allowed source (403 otherwise), and holding what Auth declares:
// every Scope and Role, at least one of ScopesAny and RolesAny (403
// otherwise). Credentials that are present but invalid are rejected with 401
// even on open endpoints: sending a bad token is an error, never silently
// "anonymous".
func (g *guard) Authorize(r *http.Request, a web.Access) (*http.Request, error) {
	id, src, authed, err := g.authenticate(r)
	if src != nil && src.guessable && g.lockout != nil && g.lockout.cfg.Enabled {
		account := basicUser(r, src)
		if err != nil && !errors.As(err, new(unavailableErr)) && !errors.As(err, new(*csrfError)) {
			g.audit(r, a, AuditAuthenticationFailed, err)
			g.lockout.fail(r, account)
			if lerr := g.lockout.lockedNow(r, account); lerr != nil {
				return r, lerr
			}
			return r, challenge(errInvalidCreds)
		}
		if authed {
			// Right credentials from a locked-out caller are refused too, or a
			// lockout would only slow a guesser down.
			if lerr := g.lockout.lockedNow(r, account); lerr != nil {
				g.audit(r, a, AuditLockedOutRequestRefused, nil)
				return r, lerr
			}
		}
	}
	if err != nil {
		var csrf *csrfError
		if errors.As(err, &csrf) {
			g.audit(r, a, "csrf_rejected", err)
			return r, errCSRF
		}
		if errors.As(err, new(unavailableErr)) {
			g.audit(r, a, "authentication_unavailable", err)
			return r, errAuthUnavailable
		}
		g.audit(r, a, "authentication_failed", err)
		return r, challenge(errInvalidCreds)
	}
	protected := a.Auth != nil || (g.defaultAccess == "authenticated" && !a.Public)
	if authed && protected {
		allowed := g.defaultSources
		if a.Auth != nil && len(a.Auth.Sources) > 0 {
			allowed = a.Auth.Sources
		}
		if len(allowed) > 0 && !slices.Contains(allowed, id.Source) {
			g.audit(r, a, "source_not_allowed", fmt.Errorf("authenticated by %q, allowed: %s", id.Source, strings.Join(allowed, "|")))
			return r, errForbidden
		}
	}
	if authed {
		id, err = g.resolve(r.Context(), src, id)
		if err != nil {
			g.audit(r, a, "grants_unavailable", err)
			if protected {
				return r, errGrantsUnavailable
			}
			id.Roles, id.Scopes = nil, nil // an open endpoint still runs, with nothing granted
		}
		r = r.WithContext(graft.WithIdentity(r.Context(), id))
	}
	if a.RateLimit != nil {
		if ok, wait := g.allow(r, a.RateLimit, id, authed); !ok {
			g.audit(r, a, "rate_limited", nil)
			return r, web.RateLimitedError(wait)
		}
	}
	if !protected {
		return r, nil
	}
	if !authed {
		g.audit(r, a, "unauthenticated", nil)
		return r, challenge(errUnauthenticated)
	}
	if a.Auth != nil {
		if missing := g.missing(id, a.Auth); missing != "" {
			g.audit(r, a, "forbidden", errors.New("missing "+missing))
			return r, errForbidden
		}
	}
	if g.policy != nil {
		if err := g.policy(r, id, a); err != nil {
			g.audit(r, a, "policy_denied", err)
			return r, err
		}
	}
	g.log.LogAttrs(r.Context(), slog.LevelDebug, "access granted",
		slog.String("endpoint", a.Endpoint), slog.String("subject", id.Subject), slog.String("source", id.Source))
	return r, nil
}

// allow spends a token of an endpoint's rate limit for the caller: the
// authenticated identity when there is one (unless the limit counts by IP),
// otherwise the client IP.
func (g *guard) allow(r *http.Request, spec *web.RateLimitSpec, id graft.Identity, authed bool) (bool, time.Duration) {
	l, ok := g.limiters.Load(spec)
	if !ok {
		l, _ = g.limiters.LoadOrStore(spec, NewLimiter(spec.Rate, spec.Burst))
	}
	key := "ip:" + rateKey(clientIP(r, g.trustProxy, max(g.proxyHops, 1)))
	if authed && !spec.ByIP {
		key = "id:" + id.Source + "\x00" + id.Subject
	}
	return l.(*Limiter).Allow(key)
}

// missing returns what the identity lacks of the declared requirement, or "".
func (g *guard) missing(id graft.Identity, sp *web.AuthSpec) string {
	// Without a catalog a scope name is satisfied by a role of that name too
	// (the original rule); with one, scopes and roles are separate.
	hasScope := func(n string) bool { return id.HasScope(n) || (!g.strict && id.HasRole(n)) }
	for _, need := range sp.Scopes {
		if !hasScope(need) {
			return need
		}
	}
	if len(sp.ScopesAny) > 0 && !slices.ContainsFunc(sp.ScopesAny, hasScope) {
		return "any of [" + strings.Join(sp.ScopesAny, " ") + "]"
	}
	for _, need := range sp.Roles {
		if !id.HasRole(need) {
			return "role " + need
		}
	}
	if len(sp.RolesAny) > 0 && !slices.ContainsFunc(sp.RolesAny, id.HasRole) {
		return "any role of [" + strings.Join(sp.RolesAny, " ") + "]"
	}
	return ""
}

// authenticate tries the sources in order; the first to recognise credentials
// decides, and a source that sees invalid credentials rejects the request.
func (g *guard) authenticate(r *http.Request) (graft.Identity, *source, bool, error) {
	for i := range g.sources {
		s := &g.sources[i]
		id, ok, err := s.auth.Authenticate(r)
		if err != nil {
			return graft.Identity{}, s, false, err // the source whose credentials failed
		}
		if ok {
			id.Source = s.name
			return id, s, true, nil
		}
	}
	return graft.Identity{}, nil, false, nil
}

// resolve replaces the identity's roles and scopes with what the source's
// resolver says, when the source has one.
func (g *guard) resolve(ctx context.Context, s *source, id graft.Identity) (graft.Identity, error) {
	if s.grants == nil {
		return id, nil
	}
	var grants Grants
	var err error
	if _, pure := s.grants.(claimsGrants); pure {
		grants, err = s.grants.Grants(ctx, id)
	} else {
		grants, err = g.cache.get(ctx, credentialKey(s.name, id), func(ctx context.Context) (Grants, error) {
			return s.grants.Grants(ctx, id)
		})
	}
	if err != nil {
		return id, err
	}
	grants = cloneGrants(grants)
	id.Roles, id.Scopes = grants.Roles, grants.Scopes
	return id, nil
}

func (g *guard) audit(r *http.Request, a web.Access, event string, cause error) {
	e := AuditEvent{Type: event, Endpoint: a.Endpoint}
	if cause != nil {
		e.Reason = cause.Error() // logged and audited, never sent to the client
	}
	if g.auditor == nil { // a guard built without New (tests)
		g.auditor = &auditor{log: g.log, trustProxy: g.trustProxy, proxyHops: g.proxyHops}
	}
	g.auditor.record(r.Context(), r, e)
}

// basicUser is the account a failed Basic login was for, so it is counted per
// account as well as per IP.
func basicUser(r *http.Request, s *source) string {
	if _, ok := s.auth.(*basicAuthenticator); !ok {
		return ""
	}
	u, _, _ := r.BasicAuth()
	return u
}

// challenge adds the WWW-Authenticate header a 401 must carry.
func challenge(e *errs.Error) error {
	return headerError{err: e, h: http.Header{"Www-Authenticate": {`Bearer realm="api"`}}}
}
