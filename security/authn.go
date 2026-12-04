package security

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Octophyn/graft"
)

// Authenticator turns request credentials into an Identity.
//
// Return ok=false when the request carries no credentials of this kind (the
// next authenticator is tried). Return an error when credentials are present
// but invalid: the request is rejected immediately with 401.
type Authenticator interface {
	Authenticate(r *http.Request) (id graft.Identity, ok bool, err error)
}

// AuthenticatorFunc adapts a function.
type AuthenticatorFunc func(r *http.Request) (graft.Identity, bool, error)

func (f AuthenticatorFunc) Authenticate(r *http.Request) (graft.Identity, bool, error) { return f(r) }

// ---- bearer JWT

type jwtAuthenticator struct {
	v                       *jwtVerifier
	rolesClaim, scopesClaim string
}

func (a *jwtAuthenticator) Authenticate(r *http.Request) (graft.Identity, bool, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return graft.Identity{}, false, nil
	}
	claims, err := a.v.verify(r.Context(), strings.TrimSpace(tok))
	if err != nil {
		return graft.Identity{}, true, err
	}
	return identityFrom(claims, a.rolesClaim, a.scopesClaim), true, nil
}

// ---- API keys

type apiKeyAuthenticator struct {
	header string
	keys   map[[32]byte]graft.Identity
}

// MinAPIKeyLength is the shortest API key APIKeys accepts: a short key can be
// guessed, so a configuration that uses one is refused when the application starts.
const MinAPIKeyLength = 16

// APIKeys authenticates a static set of keys sent in header (default
// "X-API-Key"). Keys are held only as SHA-256 hashes, and lookup is by hash,
// so response time does not depend on how much of a guess is correct. It panics
// (at startup, where it is called) if a key is shorter than MinAPIKeyLength.
func APIKeys(header string, keys map[string]graft.Identity) Authenticator {
	if header == "" {
		header = "X-API-Key"
	}
	for k := range keys {
		if len(k) < MinAPIKeyLength {
			panic(fmt.Sprintf("security: an API key is shorter than %d characters: use a long random value (for example `openssl rand -hex 24`)", MinAPIKeyLength))
		}
	}
	a := &apiKeyAuthenticator{header: http.CanonicalHeaderKey(header), keys: make(map[[32]byte]graft.Identity, len(keys))}
	for k, id := range keys {
		a.keys[sha256.Sum256([]byte(k))] = id
	}
	return a
}

func (a *apiKeyAuthenticator) Authenticate(r *http.Request) (graft.Identity, bool, error) {
	key := r.Header.Get(a.header)
	if key == "" {
		return graft.Identity{}, false, nil
	}
	id, ok := a.keys[sha256.Sum256([]byte(key))]
	if !ok {
		return graft.Identity{}, true, invalid("unknown API key")
	}
	return id, true, nil
}

// ---- HTTP Basic

type basicAuthenticator struct {
	verify func(ctx context.Context, user, pass string) (graft.Identity, error)
}

// Basic authenticates "Authorization: Basic ..." with your own verifier, which
// should compare against a password hash (see Hasher). Return any error to
// reject the login.
func Basic(verify func(ctx context.Context, user, pass string) (graft.Identity, error)) Authenticator {
	return &basicAuthenticator{verify}
}

func (a *basicAuthenticator) Authenticate(r *http.Request) (graft.Identity, bool, error) {
	user, pass, ok := r.BasicAuth()
	if !ok {
		return graft.Identity{}, false, nil
	}
	id, err := a.verify(r.Context(), user, pass)
	if err != nil {
		return graft.Identity{}, true, invalid("basic credentials rejected")
	}
	return id, true, nil
}

// ---- issuing tokens (HS256)

// Issuer signs HS256 JWTs: enough for service-to-service tokens, tests and
// simple apps whose users log in with Basic or a password endpoint. For user
// logins at scale prefer an identity provider and verify with JWKS.
type Issuer struct {
	secret   []byte
	current  func() []byte // the secret in force, for an issuer that follows rotations
	issuer   string
	audience string
	ttl      time.Duration
	now      func() time.Time
}

// NewIssuer returns an issuer. The secret must be at least 32 bytes.
func NewIssuer(secret, issuer, audience string, ttl time.Duration) (*Issuer, error) {
	if len(secret) < 32 {
		return nil, fmt.Errorf("security: JWT secret must be at least 32 characters")
	}
	if ttl <= 0 {
		ttl = time.Hour
	}
	return &Issuer{secret: []byte(secret), issuer: issuer, audience: audience, ttl: ttl, now: time.Now}, nil
}

// Issue signs a token for subject with roles and scopes. extra claims are
// added unless they collide with registered ones.
func (i *Issuer) Issue(subject string, roles, scopes []string, extra map[string]any) (token string, expires time.Time, err error) {
	now := i.now()
	expires = now.Add(i.ttl)
	claims := map[string]any{}
	for k, v := range extra {
		claims[k] = v
	}
	claims["sub"], claims["iat"], claims["exp"] = subject, now.Unix(), expires.Unix()
	if i.issuer != "" {
		claims["iss"] = i.issuer
	}
	if i.audience != "" {
		claims["aud"] = i.audience
	}
	if len(roles) > 0 {
		claims["roles"] = roles
	}
	if len(scopes) > 0 {
		claims["scope"] = strings.Join(scopes, " ")
	}
	header, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", time.Time{}, err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(payload)
	key := i.secret
	if i.current != nil {
		key = i.current()
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(signing))
	return signing + "." + enc.EncodeToString(m.Sum(nil)), expires, nil
}
