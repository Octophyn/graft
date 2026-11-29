package security

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// IntrospectionConfig configures Introspection.
type IntrospectionConfig struct {
	// URL is the provider's RFC 7662 introspection endpoint (https).
	URL string
	// ClientID and ClientSecret authenticate this service to the endpoint
	// (HTTP Basic).
	ClientID     string
	ClientSecret string `secret:"true"`
	// Issuer and Audience, when set, must match the response's iss and aud.
	Issuer   string
	Audience string
	// CacheTTL keeps a positive answer (never past the token's exp) so a busy
	// service does not call the provider on every request. Default 30s; 0 or
	// negative disables the cache. A revoked token stays accepted for up to this
	// long.
	CacheTTL time.Duration
	// RolesClaim names the response field mapped to Identity.Roles
	// (default "roles"); scopes come from "scope".
	RolesClaim string
	// SkipJWTShaped makes the authenticator ignore tokens that look like a JWT
	// (three dot-separated parts), so it can sit next to the JWT verifier and
	// handle only opaque tokens.
	SkipJWTShaped bool
	// AllowInsecure permits an http:// URL (local development only).
	AllowInsecure bool
	// Client is the HTTP client (default: 5s timeout).
	Client *http.Client
}

// Introspection authenticates opaque bearer tokens by asking the identity
// provider (RFC 7662). An inactive, expired or not-yet-valid (nbf) token is
// rejected with 401. A provider that cannot be reached or answers with an
// error fails closed with 503 AUTHENTICATION_UNAVAILABLE (see Unavailable).
// Only positive answers are cached. It returns an error when the configuration
// is unusable.
//
// The built-in JWT verifier also reads "Authorization: Bearer"; register this
// source with SkipJWTShaped when both are used, or use it alone for opaque
// tokens.
func Introspection(c IntrospectionConfig) (Authenticator, error) {
	if c.URL == "" || c.ClientID == "" {
		return nil, errors.New("security: introspection needs a url and client_id")
	}
	if !c.AllowInsecure && !isHTTPS(c.URL) {
		return nil, errors.New("security: introspection url must be https:// (AllowInsecure is for local development)")
	}
	if c.CacheTTL == 0 {
		c.CacheTTL = 30 * time.Second
	}
	if c.RolesClaim == "" {
		c.RolesClaim = "roles"
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 5 * time.Second}
	}
	return &introspector{c: c, cache: map[[32]byte]cachedIntro{}, now: time.Now}, nil
}

type cachedIntro struct {
	id      graft.Identity
	expires time.Time
}

type introspector struct {
	c     IntrospectionConfig
	now   func() time.Time
	mu    sync.Mutex
	cache map[[32]byte]cachedIntro
}

const maxIntrospectCache = 10_000

// introspectLeeway tolerates clock skew with the provider for nbf.
const introspectLeeway = 30 * time.Second

func (n *introspector) Authenticate(r *http.Request) (graft.Identity, bool, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return graft.Identity{}, false, nil
	}
	tok = strings.TrimSpace(tok)
	if n.c.SkipJWTShaped && strings.Count(tok, ".") == 2 {
		return graft.Identity{}, false, nil
	}
	if tok == "" {
		return graft.Identity{}, true, invalid("empty bearer token")
	}
	key := sha256.Sum256([]byte(tok))
	if id, ok := n.cached(key); ok {
		return id, true, nil
	}
	id, exp, err := n.ask(r.Context(), tok)
	if err != nil {
		return graft.Identity{}, true, err
	}
	n.store(key, id, exp)
	return id, true, nil
}

func (n *introspector) cached(key [32]byte) (graft.Identity, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	e, ok := n.cache[key]
	if !ok {
		return graft.Identity{}, false
	}
	if !e.expires.After(n.now()) {
		delete(n.cache, key)
		return graft.Identity{}, false
	}
	return e.id, true
}

func (n *introspector) store(key [32]byte, id graft.Identity, exp time.Time) {
	if n.c.CacheTTL <= 0 {
		return
	}
	until := n.now().Add(n.c.CacheTTL)
	if !exp.IsZero() && exp.Before(until) {
		until = exp
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.cache) >= maxIntrospectCache {
		for k, e := range n.cache {
			if !e.expires.After(n.now()) {
				delete(n.cache, k)
			}
		}
		if len(n.cache) >= maxIntrospectCache {
			clear(n.cache)
		}
	}
	n.cache[key] = cachedIntro{id, until}
}

func (n *introspector) ask(ctx context.Context, tok string) (graft.Identity, time.Time, error) {
	form := url.Values{"token": {tok}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.c.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return graft.Identity{}, time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(n.c.ClientID), url.QueryEscape(n.c.ClientSecret))
	resp, err := n.c.Client.Do(req)
	if err != nil {
		return graft.Identity{}, time.Time{}, Unavailable(fmt.Errorf("introspection endpoint unreachable: %w", err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		// The provider failed (or refused this service's own credentials): that
		// says nothing about the caller's token, so it is a 503, not a 401.
		return graft.Identity{}, time.Time{}, Unavailable(fmt.Errorf("introspection endpoint answered %d", resp.StatusCode))
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return graft.Identity{}, time.Time{}, Unavailable(errors.New("introspection response is not JSON"))
	}
	if active, _ := m["active"].(bool); !active {
		return graft.Identity{}, time.Time{}, invalid("token is not active")
	}
	if n.c.Issuer != "" {
		if iss, _ := m["iss"].(string); iss != n.c.Issuer {
			return graft.Identity{}, time.Time{}, invalid("token issuer mismatch")
		}
	}
	if n.c.Audience != "" && !claimHas(m["aud"], n.c.Audience) {
		return graft.Identity{}, time.Time{}, invalid("token audience mismatch")
	}
	sub, _ := m["sub"].(string)
	if sub == "" {
		sub, _ = m["client_id"].(string)
	}
	if sub == "" {
		return graft.Identity{}, time.Time{}, invalid("introspection response names no subject")
	}
	if f, ok := m["nbf"].(float64); ok && time.Unix(int64(f), 0).After(n.now().Add(introspectLeeway)) {
		return graft.Identity{}, time.Time{}, invalid("token is not valid yet")
	}
	var exp time.Time
	if f, ok := m["exp"].(float64); ok {
		exp = time.Unix(int64(f), 0)
		if !exp.After(n.now()) {
			return graft.Identity{}, time.Time{}, invalid("token has expired")
		}
	}
	id := identityFrom(m, n.c.RolesClaim, "scope")
	id.Subject = sub
	return id, exp, nil
}

func claimHas(v any, want string) bool {
	switch x := v.(type) {
	case string:
		return x == want
	case []any:
		for _, e := range x {
			if s, _ := e.(string); s == want {
				return true
			}
		}
	}
	return false
}
