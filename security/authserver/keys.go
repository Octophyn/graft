package authserver

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// SigningKey is an ES256 (P-256) signing key with its key id.
type SigningKey struct {
	ID  string
	Key *ecdsa.PrivateKey
}

// GenerateKey creates a new signing key with a random id.
func GenerateKey() (SigningKey, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return SigningKey{}, err
	}
	id := make([]byte, 9)
	_, _ = rand.Read(id)
	return SigningKey{ID: b64(id), Key: k}, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (k SigningKey) jwk() map[string]string {
	x, y := k.Key.PublicKey.X.FillBytes(make([]byte, 32)), k.Key.PublicKey.Y.FillBytes(make([]byte, 32))
	return map[string]string{"kty": "EC", "crv": "P-256", "kid": k.ID, "alg": "ES256", "use": "sig", "x": b64(x), "y": b64(y)}
}

func (s *Server) sign(claims map[string]any) (string, error) {
	h, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": s.cfg.Keys[0].ID, "typ": "JWT"})
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	r, ss, err := ecdsa.Sign(rand.Reader, s.cfg.Keys[0].Key, sum[:])
	if err != nil {
		return "", err
	}
	sig := append(r.FillBytes(make([]byte, 32)), ss.FillBytes(make([]byte, 32))...)
	return in + "." + b64(sig), nil
}

// verify checks a JWT this server issued (any configured key) and returns its claims.
func (s *Server) verify(tok string) (map[string]any, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || len(tok) > 16<<10 {
		return nil, errors.New("not a JWT")
	}
	hb, e1 := base64.RawURLEncoding.DecodeString(parts[0])
	cb, e2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, e3 := base64.RawURLEncoding.DecodeString(parts[2])
	if e1 != nil || e2 != nil || e3 != nil || len(sig) != 64 {
		return nil, errors.New("malformed JWT")
	}
	var hdr struct{ Alg, Kid string }
	if json.Unmarshal(hb, &hdr) != nil || hdr.Alg != "ES256" {
		return nil, errors.New("unsupported algorithm")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	ok := false
	for _, k := range s.cfg.Keys {
		if k.ID == hdr.Kid {
			ok = ecdsa.Verify(&k.Key.PublicKey, sum[:], bigInt(sig[:32]), bigInt(sig[32:]))
		}
	}
	if !ok {
		return nil, errors.New("bad signature")
	}
	var c map[string]any
	if json.Unmarshal(cb, &c) != nil {
		return nil, errors.New("malformed claims")
	}
	if c["iss"] != s.cfg.Issuer {
		return nil, errors.New("wrong issuer")
	}
	if exp, _ := c["exp"].(float64); exp == 0 || !time.Unix(int64(exp), 0).After(s.now()) {
		return nil, errors.New("expired")
	}
	return c, nil
}
