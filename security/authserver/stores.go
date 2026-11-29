package authserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"sync"
	"time"
)

// Client is a registered OAuth 2.0 client.
type Client struct {
	ID string
	// SecretHash is HashSecret of the client secret; empty makes a public client
	// (a browser or mobile app) that is identified by PKCE alone.
	SecretHash string
	// RedirectURIs are the exact callback URLs allowed (no wildcards).
	RedirectURIs []string
	// Scopes the client may request.
	Scopes []string
	// GrantTypes the client may use: "authorization_code", "refresh_token",
	// "client_credentials".
	GrantTypes []string
	// Audience goes into the access token's aud claim (the API it calls).
	Audience []string
	// FirstParty skips the consent step for this client.
	FirstParty bool
}

func (c Client) allows(grant string) bool {
	for _, g := range c.GrantTypes {
		if g == grant {
			return true
		}
	}
	return false
}

func (c Client) public() bool { return c.SecretHash == "" }

func (c Client) checkSecret(secret string) bool {
	if c.public() {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(HashSecret(secret)), []byte(c.SecretHash)) == 1
}

// HashSecret returns the digest to store for a client secret. Client secrets are
// long random values, so a fast digest is appropriate (unlike passwords).
func HashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// ClientStore looks clients up.
type ClientStore interface {
	Client(ctx context.Context, id string) (Client, bool, error)
}

// StaticClients is a ClientStore over a fixed list.
func StaticClients(clients ...Client) ClientStore {
	m := make(staticClients, len(clients))
	for _, c := range clients {
		m[c.ID] = c
	}
	return m
}

type staticClients map[string]Client

func (s staticClients) Client(_ context.Context, id string) (Client, bool, error) {
	c, ok := s[id]
	return c, ok, nil
}

// Grant is what a user approved for a client: the data behind an authorization
// code and, copied forward, a refresh token.
type Grant struct {
	ClientID    string
	Subject     string
	Roles       []string
	Claims      map[string]any
	Scopes      []string
	RedirectURI string
	Challenge   string
	Nonce       string
	AuthTime    time.Time
	Expires     time.Time
	// Family ties a refresh-token chain together for reuse detection.
	Family string
}

// CodeStore keeps authorization codes by digest. Take is atomic and single-use.
type CodeStore interface {
	Put(ctx context.Context, key string, g Grant) error
	Take(ctx context.Context, key string) (Grant, bool, error)
}

// RotateResult is the outcome of presenting a refresh token.
type RotateResult int

// Outcomes of RefreshStore.Rotate.
const (
	RefreshUnknown RotateResult = iota // never issued, expired or revoked
	RefreshOK                          // valid; now marked used
	RefreshReused                      // already used: the chain is compromised
)

// RefreshStore keeps refresh tokens by digest.
type RefreshStore interface {
	Put(ctx context.Context, key string, g Grant) error
	// Rotate atomically marks the token used and returns its grant, if it was
	// issued to clientID. A token that was already used returns RefreshReused
	// (and the caller revokes the family). A token of another client is
	// RefreshUnknown and is left as it is: presenting someone else's stolen
	// token must neither use it up nor trigger the reuse revocation of its
	// rightful client's family.
	Rotate(ctx context.Context, key, clientID string) (Grant, RotateResult, error)
	// RevokeFamily invalidates every token of a family.
	RevokeFamily(ctx context.Context, family string) error
	// Revoke invalidates one token's family; unknown tokens are ignored.
	Revoke(ctx context.Context, key string) error
}

// MemoryStore implements CodeStore and RefreshStore in process (single
// instance; tokens are lost on restart).
type MemoryStore struct {
	mu      sync.Mutex
	codes   map[string]Grant
	refresh map[string]*refreshEntry
	revoked map[string]time.Time // family -> until
}

type refreshEntry struct {
	g    Grant
	used bool
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{codes: map[string]Grant{}, refresh: map[string]*refreshEntry{}, revoked: map[string]time.Time{}}
}

// Put implements CodeStore.
func (m *MemoryStore) Put(_ context.Context, key string, g Grant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, v := range m.codes {
		if !v.Expires.After(now) {
			delete(m.codes, k)
		}
	}
	m.codes[key] = g
	return nil
}

// Take implements CodeStore.
func (m *MemoryStore) Take(_ context.Context, key string) (Grant, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.codes[key]
	delete(m.codes, key)
	if !ok || !g.Expires.After(time.Now()) {
		return Grant{}, false, nil
	}
	return g, true, nil
}

// refreshStore adapts MemoryStore to RefreshStore, whose Put clashes with CodeStore.Put.
type refreshStore struct{ m *MemoryStore }

// Refresh returns the RefreshStore view of m.
func (m *MemoryStore) Refresh() RefreshStore { return refreshStore{m} }

func (r refreshStore) Put(_ context.Context, key string, g Grant) error {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	now := time.Now()
	for k, v := range r.m.refresh {
		if !v.g.Expires.After(now) {
			delete(r.m.refresh, k)
		}
	}
	r.m.refresh[key] = &refreshEntry{g: g}
	return nil
}

func (r refreshStore) Rotate(_ context.Context, key, clientID string) (Grant, RotateResult, error) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	e, ok := r.m.refresh[key]
	if !ok || !e.g.Expires.After(time.Now()) || e.g.ClientID != clientID {
		return Grant{}, RefreshUnknown, nil
	}
	if until, gone := r.m.revoked[e.g.Family]; gone && until.After(time.Now()) {
		return Grant{}, RefreshUnknown, nil
	}
	if e.used {
		return e.g, RefreshReused, nil
	}
	e.used = true
	return e.g, RefreshOK, nil
}

func (r refreshStore) RevokeFamily(_ context.Context, family string) error {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	r.m.revoked[family] = time.Now().Add(365 * 24 * time.Hour)
	return nil
}

func (r refreshStore) Revoke(ctx context.Context, key string) error {
	r.m.mu.Lock()
	e, ok := r.m.refresh[key]
	r.m.mu.Unlock()
	if !ok {
		return nil
	}
	return r.RevokeFamily(ctx, e.g.Family)
}
