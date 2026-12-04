package security

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
)

// errInvalidToken wraps the reason (kept for audit logs, never sent to clients).
type errInvalidToken struct{ reason string }

func (e errInvalidToken) Error() string { return "invalid token: " + e.reason }

func invalid(format string, a ...any) error { return errInvalidToken{fmt.Sprintf(format, a...)} }

// verifyKey is a key usable for verification: an HMAC secret or a public key.
type verifyKey struct {
	secret []byte
	pub    crypto.PublicKey
}

// keySource finds the key for a token's header.
type keySource interface {
	key(ctx context.Context, kid string) (verifyKey, error)
}

type staticKey verifyKey

func (s staticKey) key(context.Context, string) (verifyKey, error) { return verifyKey(s), nil }

// hmacKeys is the jwt.secret. A rotation (a secret reference whose value
// changed) replaces it; tokens signed with the previous secret are accepted
// until the rotation grace ends, so tokens issued just before are not cut off.
type hmacKeys struct {
	mu    sync.RWMutex
	cur   []byte
	prev  []byte
	until time.Time
	now   func() time.Time
}

func (h *hmacKeys) key(context.Context, string) (verifyKey, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return verifyKey{secret: h.cur}, nil
}

// previous returns the replaced secret while its grace lasts.
func (h *hmacKeys) previous() (verifyKey, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.prev == nil || !h.now().Before(h.until) {
		return verifyKey{}, false
	}
	return verifyKey{secret: h.prev}, true
}

func (h *hmacKeys) current() []byte {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cur
}

func (h *hmacKeys) rotate(secret []byte, grace time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prev, h.cur, h.until = h.cur, secret, h.now().Add(grace)
}

// jwtVerifier validates compact JWS tokens. Hardening, deliberately:
//   - the algorithm must be in the allowlist AND match the key's type, which
//     prevents "alg: none" and RS/HS key-confusion attacks;
//   - "crit" headers (which we cannot honour) are rejected;
//   - exp is required unless configured otherwise;
//   - signatures are compared in constant time.
type jwtVerifier struct {
	keys          keySource
	algs          map[string]bool
	issuer        string
	audience      []string
	leeway        time.Duration
	requireExpiry bool
	now           func() time.Time
}

var hashes = map[string]func() hash.Hash{
	"256": sha256.New, "384": sha512.New384, "512": sha512.New,
}

// maxTokenBytes bounds what is parsed per request. Real tokens are a few hundred
// bytes to a few KiB; the header limit alone (1 MiB) would let every request make
// the server decode and parse a megabyte.
const maxTokenBytes = 16 << 10

func (v *jwtVerifier) verify(ctx context.Context, token string) (map[string]any, error) {
	if len(token) > maxTokenBytes {
		return nil, invalid("token is larger than %d bytes", maxTokenBytes)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, invalid("not a compact JWS")
	}
	var hdr struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
	}
	if err := decodePart(parts[0], &hdr); err != nil {
		return nil, invalid("malformed header")
	}
	switch {
	case hdr.Alg == "" || strings.EqualFold(hdr.Alg, "none"):
		return nil, invalid("unsigned tokens are not accepted")
	case !v.algs[hdr.Alg]:
		return nil, invalid("algorithm %q is not allowed", hdr.Alg)
	case len(hdr.Crit) > 0:
		return nil, invalid("unsupported critical header")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, invalid("malformed signature")
	}
	key, err := v.keys.key(ctx, hdr.Kid)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if err := verifySignature(hdr.Alg, key, parts[0]+"."+parts[1], sig); err != nil {
		// A secret just rotated: the previous one is still accepted for a while.
		prev, rotating := v.keys.(interface{ previous() (verifyKey, bool) })
		if !rotating {
			return nil, err
		}
		pk, ok := prev.previous()
		if !ok || verifySignature(hdr.Alg, pk, parts[0]+"."+parts[1], sig) != nil {
			return nil, err
		}
	}
	var claims map[string]any
	if err := decodePart(parts[1], &claims); err != nil {
		return nil, invalid("malformed claims")
	}
	if err := v.validate(claims); err != nil {
		return nil, err
	}
	return claims, nil
}

func decodePart(p string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

func verifySignature(alg string, key verifyKey, input string, sig []byte) error {
	if len(alg) != 5 && alg != "EdDSA" {
		return invalid("unsupported algorithm %q", alg)
	}
	if alg == "EdDSA" {
		pub, ok := key.pub.(ed25519.PublicKey)
		if !ok || !ed25519.Verify(pub, []byte(input), sig) {
			return invalid("bad signature")
		}
		return nil
	}
	newHash, ok := hashes[alg[2:]]
	if !ok {
		return invalid("unsupported algorithm %q", alg)
	}
	switch alg[:2] {
	case "HS":
		if len(key.secret) == 0 {
			return invalid("algorithm %s needs a shared secret, but the key is public", alg)
		}
		m := hmac.New(newHash, key.secret)
		m.Write([]byte(input))
		if !hmac.Equal(m.Sum(nil), sig) {
			return invalid("bad signature")
		}
	case "RS":
		pub, ok := key.pub.(*rsa.PublicKey)
		if !ok {
			return invalid("algorithm %s does not match the key type", alg)
		}
		if pub.N.BitLen() < 2048 { // a short key can be factored: its signatures are forgeable
			return invalid("RSA key shorter than 2048 bits")
		}
		h := newHash()
		h.Write([]byte(input))
		ch, _ := cryptoHash(alg[2:])
		if err := rsa.VerifyPKCS1v15(pub, ch, h.Sum(nil), sig); err != nil {
			return invalid("bad signature")
		}
	case "ES":
		pub, ok := key.pub.(*ecdsa.PublicKey)
		if !ok {
			return invalid("algorithm %s does not match the key type", alg)
		}
		size := (pub.Curve.Params().BitSize + 7) / 8
		if want := map[string]elliptic.Curve{"256": elliptic.P256(), "384": elliptic.P384(), "512": elliptic.P521()}[alg[2:]]; want != pub.Curve {
			return invalid("algorithm %s does not match the key's curve", alg)
		}
		if len(sig) != 2*size {
			return invalid("bad signature length")
		}
		h := newHash()
		h.Write([]byte(input))
		r, s := new(big.Int).SetBytes(sig[:size]), new(big.Int).SetBytes(sig[size:])
		if !ecdsa.Verify(pub, h.Sum(nil), r, s) {
			return invalid("bad signature")
		}
	default:
		return invalid("unsupported algorithm %q", alg)
	}
	return nil
}

func cryptoHash(bits string) (crypto.Hash, bool) {
	switch bits {
	case "256":
		return crypto.SHA256, true
	case "384":
		return crypto.SHA384, true
	case "512":
		return crypto.SHA512, true
	}
	return 0, false
}

// maxClaimTime is the year 9999 in seconds: far beyond any real expiry.
const maxClaimTime = 253402300799

func (v *jwtVerifier) validate(c map[string]any) error {
	now := v.now()
	num := func(name string) (time.Time, bool, error) {
		raw, ok := c[name]
		if !ok {
			return time.Time{}, false, nil
		}
		f, ok := raw.(float64)
		// NaN, infinities and values beyond any real date have no meaning as a time,
		// and converting them to an integer is platform-dependent (a huge exp could
		// wrap to "expired" on one architecture and "never expires" on another).
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) || f < -maxClaimTime || f > maxClaimTime {
			return time.Time{}, false, invalid("claim %s is not a valid time", name)
		}
		return time.Unix(int64(f), 0), true, nil
	}
	exp, hasExp, err := num("exp")
	if err != nil {
		return err
	}
	switch {
	case hasExp && !now.Before(exp.Add(v.leeway)):
		return invalid("token expired")
	case !hasExp && v.requireExpiry:
		return invalid("token has no expiry")
	}
	if nbf, ok, err := num("nbf"); err != nil {
		return err
	} else if ok && now.Add(v.leeway).Before(nbf) {
		return invalid("token is not valid yet")
	}
	if v.issuer != "" {
		if iss, _ := c["iss"].(string); iss != v.issuer {
			return invalid("unexpected issuer")
		}
	}
	if len(v.audience) > 0 && !audienceMatches(c["aud"], v.audience) {
		return invalid("unexpected audience")
	}
	return nil
}

func audienceMatches(claim any, want []string) bool {
	var have []string
	switch a := claim.(type) {
	case string:
		have = []string{a}
	case []any:
		for _, x := range a {
			if s, ok := x.(string); ok {
				have = append(have, s)
			}
		}
	}
	for _, h := range have {
		for _, w := range want {
			if h == w {
				return true
			}
		}
	}
	return false
}

// identityFrom maps verified claims onto a graft.Identity.
func identityFrom(claims map[string]any, rolesClaim, scopesClaim string) graft.Identity {
	id := graft.Identity{Claims: claims}
	id.Subject, _ = claims["sub"].(string)
	id.Roles = stringList(lookupPath(claims, rolesClaim))
	id.Scopes = stringList(lookupPath(claims, scopesClaim))
	if scopesClaim == "scope" && id.Scopes == nil { // OAuth2 alternates
		id.Scopes = stringList(claims["scp"])
	}
	return id
}

func lookupPath(m map[string]any, path string) any {
	var cur any = m
	for _, seg := range strings.Split(path, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[seg]
	}
	return cur
}

// stringList accepts an array or a space-separated string.
func stringList(v any) []string {
	switch t := v.(type) {
	case string:
		return strings.Fields(t)
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

var errNoCredentials = errors.New("no credentials")
