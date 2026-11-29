package security

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// jwksSource fetches a JSON Web Key Set and caches it. It refreshes when it
// meets an unknown key id (the provider rotated keys) but not more often than
// minRefresh, so a flood of tokens with bogus kids cannot turn Graft into a
// denial-of-service tool against the identity provider.
type jwksSource struct {
	url        func(ctx context.Context) (string, error) // resolved lazily (OIDC discovery)
	client     *http.Client
	ttl        time.Duration
	minRefresh time.Duration
	now        func() time.Time

	mu         sync.Mutex
	keys       map[string]crypto.PublicKey
	order      []string // kids in document order, for tokens without kid
	fetchedAt  time.Time
	lastErr    error
	refreshing chan struct{} // non-nil while a fetch is in flight; closed when it ends
}

func newJWKS(url func(context.Context) (string, error), client *http.Client) *jwksSource {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &jwksSource{url: url, client: client, ttl: time.Hour, minRefresh: 10 * time.Second, now: time.Now}
}

// key returns the key for kid. It never holds the lock across a network call:
// a key that is known is returned at once (a stale one triggers a background
// refresh), and only a caller presenting an unknown key id waits, together with
// every other such caller, for one shared fetch. Otherwise a flood of tokens with
// bogus key ids would stall every authentication for as long as a fetch takes.
func (j *jwksSource) key(ctx context.Context, kid string) (verifyKey, error) {
	j.mu.Lock()
	k, known := j.lookup(kid)
	age := j.now().Sub(j.fetchedAt)
	if known && age < j.ttl {
		j.mu.Unlock()
		return verifyKey{pub: k}, nil
	}
	allowed := j.fetchedAt.IsZero() || age >= j.minRefresh
	if known { // stale but usable: keep serving it while the keys are refreshed
		if allowed && j.refreshing == nil {
			j.beginRefreshLocked()
		}
		j.mu.Unlock()
		return verifyKey{pub: k}, nil
	}
	wait := j.refreshing
	if wait == nil {
		if !allowed { // fetched a moment ago: an unknown id is unknown
			err := j.lastErr
			j.mu.Unlock()
			if err != nil {
				return verifyKey{}, fmt.Errorf("fetching keys: %w", err)
			}
			return verifyKey{}, fmt.Errorf("unknown key id %q", kid)
		}
		wait = j.beginRefreshLocked()
	}
	j.mu.Unlock()

	select {
	case <-wait:
	case <-ctx.Done():
		return verifyKey{}, ctx.Err()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if k, ok := j.lookup(kid); ok {
		return verifyKey{pub: k}, nil
	}
	if j.lastErr != nil {
		return verifyKey{}, fmt.Errorf("fetching keys: %w", j.lastErr)
	}
	return verifyKey{}, fmt.Errorf("unknown key id %q", kid)
}

// beginRefreshLocked starts one background fetch and returns the channel that is
// closed when it ends. The fetch has its own deadline, so one caller giving up
// does not cancel it for the others. The caller holds j.mu.
func (j *jwksSource) beginRefreshLocked() chan struct{} {
	done := make(chan struct{})
	j.refreshing = done
	j.fetchedAt = j.now() // count failed attempts too, so outages are not hammered
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		keys, order, err := j.fetch(ctx)
		j.mu.Lock()
		if err == nil {
			j.keys, j.order = keys, order
		}
		j.lastErr = err
		j.refreshing = nil
		j.mu.Unlock()
		close(done)
	}()
	return done
}

func (j *jwksSource) lookup(kid string) (crypto.PublicKey, bool) {
	if kid == "" {
		if len(j.order) == 1 { // a one-key set needs no kid
			return j.keys[j.order[0]], true
		}
		return nil, false
	}
	k, ok := j.keys[kid]
	return k, ok
}

// prefetch loads the keys now (best effort at startup).
func (j *jwksSource) prefetch(ctx context.Context) error {
	j.mu.Lock()
	j.fetchedAt = j.now()
	j.mu.Unlock()
	keys, order, err := j.fetch(ctx)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err == nil {
		j.keys, j.order = keys, order
	}
	j.lastErr = err
	return err
}

// fetch downloads and parses the key set. It touches no shared state.
func (j *jwksSource) fetch(ctx context.Context) (map[string]crypto.PublicKey, []string, error) {
	u, err := j.url(ctx)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := j.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("JWKS endpoint returned %s", res.Status)
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("decoding JWKS: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	var order []string
	for _, k := range doc.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := k.public()
		if err != nil {
			continue // skip keys we cannot use (unsupported kty/curve, weak RSA), keep the rest
		}
		keys[k.Kid] = pub
		order = append(order, k.Kid)
	}
	if len(keys) == 0 {
		return nil, nil, fmt.Errorf("JWKS contains no usable signing keys")
	}
	return keys, order, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func (k jwk) public() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err1 := b64(k.N)
		e, err2 := b64(k.E)
		if err1 != nil || err2 != nil || len(n) == 0 || len(e) == 0 {
			return nil, fmt.Errorf("bad RSA key")
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pub.N.BitLen() < 2048 {
			return nil, fmt.Errorf("RSA key shorter than 2048 bits")
		}
		return pub, nil
	case "EC":
		curve := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384(), "P-521": elliptic.P521()}[k.Crv]
		x, err1 := b64(k.X)
		y, err2 := b64(k.Y)
		if curve == nil || err1 != nil || err2 != nil {
			return nil, fmt.Errorf("bad EC key")
		}
		size := (curve.Params().BitSize + 7) / 8
		point := make([]byte, 1+2*size) // uncompressed point; parsing validates it is on the curve
		point[0] = 4
		if len(x) > size || len(y) > size {
			return nil, fmt.Errorf("bad EC coordinates")
		}
		copy(point[1+size-len(x):], x)
		copy(point[1+2*size-len(y):], y)
		return ecdsa.ParseUncompressedPublicKey(curve, point)
	case "OKP":
		x, err := b64(k.X)
		if k.Crv != "Ed25519" || err != nil || len(x) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("bad OKP key")
		}
		return ed25519.PublicKey(x), nil
	}
	return nil, fmt.Errorf("unsupported key type %q", k.Kty)
}

// discover resolves the JWKS URL from OIDC discovery and checks the document
// names the issuer we asked about (protects against mix-up attacks).
func discover(client *http.Client, issuer string) func(context.Context) (string, error) {
	var (
		mu   sync.Mutex
		done string
	)
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if done != "" {
			return done, nil
		}
		u := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", err
		}
		res, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("OIDC discovery: %w", err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("OIDC discovery returned %s", res.Status)
		}
		var doc struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&doc); err != nil {
			return "", fmt.Errorf("OIDC discovery: %w", err)
		}
		if strings.TrimRight(doc.Issuer, "/") != strings.TrimRight(issuer, "/") {
			return "", fmt.Errorf("OIDC discovery: document issuer %q does not match configured issuer %q", doc.Issuer, issuer)
		}
		if doc.JWKSURI == "" {
			return "", fmt.Errorf("OIDC discovery: no jwks_uri")
		}
		done = doc.JWKSURI
		return done, nil
	}
}
