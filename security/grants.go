package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// Grants are the roles and permissions a caller holds.
type Grants struct {
	// Roles the caller holds ("admin").
	Roles []string
	// Scopes are the permissions the caller holds ("orders:read").
	Scopes []string
}

// GrantResolver decides what an authenticated caller holds. A source (see
// WithSource) pairs its authenticator, which says who the caller is, with a
// resolver, which says what they may do: from the token, from a database, from
// a provider. The result replaces the roles and scopes of the Identity and is
// cached (WithGrantsTTL) per source, subject and credential: two tokens of the
// same subject that carry different claims are resolved separately, so a
// narrowly scoped token never borrows the grants of a broader one.
type GrantResolver interface {
	// Grants returns what id holds. id is what the authenticator produced,
	// including Subject and Claims.
	Grants(ctx context.Context, id graft.Identity) (Grants, error)
}

// GrantsFunc adapts a function to a GrantResolver.
type GrantsFunc func(ctx context.Context, id graft.Identity) (Grants, error)

// Grants implements GrantResolver.
func (f GrantsFunc) Grants(ctx context.Context, id graft.Identity) (Grants, error) {
	return f(ctx, id)
}

// GrantsFromClaims reads grants from the identity's claims, using the same
// claim names and dotted paths as jwt.roles_claim and jwt.scopes_claim.
// It reads only the credential, so its result is never cached.
func GrantsFromClaims(rolesClaim, scopesClaim string) GrantResolver {
	return claimsGrants{rolesClaim, scopesClaim}
}

// claimsGrants is GrantsFromClaims. The guard recognises it and skips the
// cache: reading two claims is cheaper than a cache lookup.
type claimsGrants struct{ roles, scopes string }

func (c claimsGrants) Grants(_ context.Context, id graft.Identity) (Grants, error) {
	g := Grants{
		Roles:  stringList(lookupPath(id.Claims, c.roles)),
		Scopes: stringList(lookupPath(id.Claims, c.scopes)),
	}
	if c.scopes == "scope" && g.Scopes == nil {
		g.Scopes = stringList(id.Claims["scp"])
	}
	return g, nil
}

// grantCache caches resolved grants per (source, subject) for a TTL and lets
// concurrent requests for the same key share one lookup. Errors are never
// cached.
type grantCache struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu sync.Mutex
	m  map[string]*grantEntry
}

type grantEntry struct {
	done   chan struct{} // closed when the lookup finished
	grants Grants
	err    error
	exp    time.Time
}

func newGrantCache(ttl time.Duration) *grantCache {
	return &grantCache{ttl: ttl, max: 10_000, now: time.Now, m: map[string]*grantEntry{}}
}

// grantKey is the cache key prefix of one caller; credentialKey completes it.
func grantKey(source, subject string) string { return source + "\x00" + subject + "\x00" }

// credentialKey identifies what the authenticator produced for this request:
// the roles, scopes and claims of the credential. fmt prints maps with sorted
// keys, so equal claims give equal keys; a value that prints differently each
// time (a pointer) only costs a cache miss.
func credentialKey(source string, id graft.Identity) string {
	h := sha256.New()
	fmt.Fprint(h, id.Roles, "\x00", id.Scopes, "\x00", id.Claims)
	return grantKey(source, id.Subject) + hex.EncodeToString(h.Sum(nil))
}

func (c *grantCache) get(ctx context.Context, key string, load func(context.Context) (Grants, error)) (Grants, error) {
	if c.ttl <= 0 || key == "" {
		return load(ctx)
	}
	c.mu.Lock()
	if e, ok := c.m[key]; ok {
		select {
		case <-e.done: // finished: usable until it expires
			if e.err == nil && c.now().Before(e.exp) {
				c.mu.Unlock()
				return e.grants, nil
			}
		default: // in flight: wait for it
			c.mu.Unlock()
			select {
			case <-e.done:
				return e.grants, e.err
			case <-ctx.Done():
				return Grants{}, ctx.Err()
			}
		}
	}
	e := &grantEntry{done: make(chan struct{})}
	c.evictLocked()
	c.m[key] = e
	c.mu.Unlock()

	// The lookup is shared, so one caller going away must not fail the others.
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	e.grants, e.err = load(lctx)
	e.exp = c.now().Add(c.ttl)
	c.mu.Lock()
	if e.err != nil && c.m[key] == e {
		delete(c.m, key)
	}
	c.mu.Unlock()
	close(e.done)
	return e.grants, e.err
}

// evictLocked keeps the cache bounded: expired entries go first, then any.
func (c *grantCache) evictLocked() {
	if len(c.m) < c.max {
		return
	}
	now := c.now()
	for k, e := range c.m {
		select {
		case <-e.done:
			if !now.Before(e.exp) {
				delete(c.m, k)
			}
		default:
		}
	}
	for k := range c.m {
		if len(c.m) < c.max {
			return
		}
		delete(c.m, k)
	}
}

// invalidate drops every cached credential of one caller (prefix from grantKey).
func (c *grantCache) invalidate(prefix string) {
	c.mu.Lock()
	for k := range c.m {
		if strings.HasPrefix(k, prefix) {
			delete(c.m, k)
		}
	}
	c.mu.Unlock()
}

func (c *grantCache) invalidateAll() {
	c.mu.Lock()
	clear(c.m)
	c.mu.Unlock()
}

func cloneGrants(g Grants) Grants {
	return Grants{Roles: slices.Clone(g.Roles), Scopes: slices.Clone(g.Scopes)}
}
