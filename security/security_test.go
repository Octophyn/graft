package security

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

const secret32 = "0123456789abcdef0123456789abcdef"

var enc = base64.RawURLEncoding

// sign builds a compact JWS with an arbitrary header, so tests can forge
// tokens an honest issuer never would.
func sign(t *testing.T, header, claims map[string]any, signer func(input string) []byte) string {
	t.Helper()
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	in := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	return in + "." + enc.EncodeToString(signer(in))
}

func hs(alg string, key []byte) func(string) []byte {
	return func(in string) []byte {
		newHash := hashes[alg[2:]]
		m := newHMAC(newHash, key)
		m.Write([]byte(in))
		return m.Sum(nil)
	}
}

func claimsFor(extra map[string]any) map[string]any {
	c := map[string]any{"sub": "ada", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

// ---- JWT verification (HS)

func hsVerifier(opts func(*jwtVerifier)) *jwtVerifier {
	v := &jwtVerifier{keys: staticKey{secret: []byte(secret32)}, algs: map[string]bool{"HS256": true, "HS384": true, "HS512": true},
		leeway: 30 * time.Second, requireExpiry: true, now: time.Now}
	if opts != nil {
		opts(v)
	}
	return v
}

func TestJWTRejections(t *testing.T) {
	hdr := map[string]any{"alg": "HS256", "typ": "JWT"}
	good := sign(t, hdr, claimsFor(nil), hs("HS256", []byte(secret32)))
	v := hsVerifier(nil)
	if _, err := v.verify(context.Background(), good); err != nil {
		t.Fatalf("a valid token must verify: %v", err)
	}
	cases := map[string]struct {
		token string
		v     *jwtVerifier
		want  string
	}{
		"tampered payload": {func() string {
			p := strings.Split(good, ".")
			forged, _ := json.Marshal(claimsFor(map[string]any{"sub": "root"}))
			return p[0] + "." + enc.EncodeToString(forged) + "." + p[2]
		}(), v, "bad signature"},
		"wrong secret":    {sign(t, hdr, claimsFor(nil), hs("HS256", []byte("another-secret-another-secret-0000"))), v, "bad signature"},
		"alg none":        {sign(t, map[string]any{"alg": "none"}, claimsFor(nil), func(string) []byte { return nil }), v, "unsigned"},
		"alg None (case)": {sign(t, map[string]any{"alg": "None"}, claimsFor(nil), func(string) []byte { return nil }), v, "unsigned"},
		"alg not in allowlist": {sign(t, map[string]any{"alg": "HS512"}, claimsFor(nil), hs("HS512", []byte(secret32))),
			hsVerifier(func(v *jwtVerifier) { v.algs = map[string]bool{"HS256": true} }), "not allowed"},
		"expired":       {sign(t, hdr, claimsFor(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}), hs("HS256", []byte(secret32))), v, "expired"},
		"not yet valid": {sign(t, hdr, claimsFor(map[string]any{"nbf": time.Now().Add(time.Hour).Unix()}), hs("HS256", []byte(secret32))), v, "not valid yet"},
		"no expiry":     {sign(t, hdr, map[string]any{"sub": "ada"}, hs("HS256", []byte(secret32))), v, "no expiry"},
		"wrong issuer": {sign(t, hdr, claimsFor(map[string]any{"iss": "evil"}), hs("HS256", []byte(secret32))),
			hsVerifier(func(v *jwtVerifier) { v.issuer = "good" }), "issuer"},
		"wrong audience": {sign(t, hdr, claimsFor(map[string]any{"aud": []string{"other"}}), hs("HS256", []byte(secret32))),
			hsVerifier(func(v *jwtVerifier) { v.audience = []string{"api"} }), "audience"},
		"critical header": {sign(t, map[string]any{"alg": "HS256", "crit": []string{"x"}}, claimsFor(nil), hs("HS256", []byte(secret32))), v, "critical"},
		"not a JWT":       {"abc.def", v, "compact"},
		"garbage header":  {"%%%.e30.e30", v, "malformed header"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := c.v.verify(context.Background(), c.token)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestJWTLeewayAudienceAndOptionalExpiry(t *testing.T) {
	hdr := map[string]any{"alg": "HS256"}
	almostExpired := sign(t, hdr, claimsFor(map[string]any{"exp": time.Now().Add(-10 * time.Second).Unix()}), hs("HS256", []byte(secret32)))
	if _, err := hsVerifier(nil).verify(context.Background(), almostExpired); err != nil {
		t.Fatalf("30s of leeway covers 10s of clock skew: %v", err)
	}
	for _, aud := range []any{"api", []string{"x", "api"}} {
		tok := sign(t, hdr, claimsFor(map[string]any{"aud": aud}), hs("HS256", []byte(secret32)))
		if _, err := hsVerifier(func(v *jwtVerifier) { v.audience = []string{"api"} }).verify(context.Background(), tok); err != nil {
			t.Fatalf("aud %v: %v", aud, err)
		}
	}
	noExp := sign(t, hdr, map[string]any{"sub": "svc"}, hs("HS256", []byte(secret32)))
	if _, err := hsVerifier(func(v *jwtVerifier) { v.requireExpiry = false }).verify(context.Background(), noExp); err != nil {
		t.Fatalf("require_expiry=false: %v", err)
	}
}

func TestIdentityMapping(t *testing.T) {
	id := identityFrom(map[string]any{"sub": "ada", "roles": []any{"admin", "dev"}, "scope": "orders:read orders:write"}, "roles", "scope")
	if id.Subject != "ada" || strings.Join(id.Roles, ",") != "admin,dev" || strings.Join(id.Scopes, ",") != "orders:read,orders:write" {
		t.Fatalf("%+v", id)
	}
	kc := identityFrom(map[string]any{"sub": "k", "realm_access": map[string]any{"roles": []any{"offline_access", "staff"}}, "scp": []any{"a", "b"}},
		"realm_access.roles", "scope")
	if strings.Join(kc.Roles, ",") != "offline_access,staff" || strings.Join(kc.Scopes, ",") != "a,b" {
		t.Fatalf("nested roles claim and the scp alternate: %+v", kc)
	}
}

// ---- JWKS, OIDC

type keyServer struct {
	*httptest.Server
	mu      sync.Mutex
	keys    []map[string]any
	fetches atomic.Int32
	down    atomic.Bool
}

func (k *keyServer) setKeys(keys ...map[string]any) { k.mu.Lock(); k.keys = keys; k.mu.Unlock() }

func newKeyServer(t *testing.T, issuerOverride string) *keyServer {
	ks := &keyServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		ks.fetches.Add(1)
		if ks.down.Load() {
			http.Error(w, "down", 503)
			return
		}
		ks.mu.Lock()
		defer ks.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": ks.keys})
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		iss := ks.URL
		if issuerOverride != "" {
			iss = issuerOverride
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": iss, "jwks_uri": ks.URL + "/jwks"})
	})
	ks.Server = httptest.NewServer(mux)
	t.Cleanup(ks.Close)
	return ks
}

func rsaJWK(kid string, k *rsa.PublicKey) map[string]any {
	return map[string]any{"kty": "RSA", "kid": kid, "use": "sig", "n": enc.EncodeToString(k.N.Bytes()), "e": enc.EncodeToString(big1(k.E))}
}

func big1(e int) []byte { return []byte{byte(e >> 16), byte(e >> 8), byte(e)} }

func ecJWK(kid string, k *ecdsa.PublicKey) map[string]any {
	size := (k.Curve.Params().BitSize + 7) / 8
	x, y := make([]byte, size), make([]byte, size)
	k.X.FillBytes(x)
	k.Y.FillBytes(y)
	return map[string]any{"kty": "EC", "kid": kid, "crv": "P-" + fmt.Sprint(k.Curve.Params().BitSize), "x": enc.EncodeToString(x), "y": enc.EncodeToString(y)}
}

func rs256(k *rsa.PrivateKey) func(string) []byte {
	return func(in string) []byte {
		d := sha256.Sum256([]byte(in))
		s, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, d[:])
		return s
	}
}

func es(k *ecdsa.PrivateKey, h func([]byte) []byte) func(string) []byte {
	return func(in string) []byte {
		r, s, _ := ecdsa.Sign(rand.Reader, k, h([]byte(in)))
		size := (k.Curve.Params().BitSize + 7) / 8
		out := make([]byte, 2*size)
		r.FillBytes(out[:size])
		s.FillBytes(out[size:])
		return out
	}
}

func sha256sum(b []byte) []byte { d := sha256.Sum256(b); return d[:] }
func sha384sum(b []byte) []byte { d := sha512.Sum384(b); return d[:] }

func jwksVerifier(ks *keyServer) (*jwtVerifier, *jwksSource) {
	src := newJWKS(func(context.Context) (string, error) { return ks.URL + "/jwks", nil }, nil)
	return &jwtVerifier{keys: src, requireExpiry: true, now: time.Now, leeway: time.Second,
		algs: map[string]bool{"RS256": true, "ES256": true, "ES384": true, "EdDSA": true, "HS256": true}}, src
}

func TestJWKSAlgorithms(t *testing.T) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	e256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	e384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	ks := newKeyServer(t, "")
	ks.setKeys(rsaJWK("rsa1", &rk.PublicKey), ecJWK("ec256", &e256.PublicKey), ecJWK("ec384", &e384.PublicKey),
		map[string]any{"kty": "OKP", "crv": "Ed25519", "kid": "ed1", "x": enc.EncodeToString(edPub)})
	v, _ := jwksVerifier(ks)
	ctx := context.Background()
	ok := map[string]string{
		"RS256": sign(t, map[string]any{"alg": "RS256", "kid": "rsa1"}, claimsFor(nil), rs256(rk)),
		"ES256": sign(t, map[string]any{"alg": "ES256", "kid": "ec256"}, claimsFor(nil), es(e256, sha256sum)),
		"ES384": sign(t, map[string]any{"alg": "ES384", "kid": "ec384"}, claimsFor(nil), es(e384, sha384sum)),
		"EdDSA": sign(t, map[string]any{"alg": "EdDSA", "kid": "ed1"}, claimsFor(nil), func(in string) []byte { return ed25519.Sign(edPriv, []byte(in)) }),
	}
	for alg, tok := range ok {
		if _, err := v.verify(ctx, tok); err != nil {
			t.Errorf("%s: %v", alg, err)
		}
	}
	// a signature from a different key under a known kid is rejected
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	forged := sign(t, map[string]any{"alg": "RS256", "kid": "rsa1"}, claimsFor(nil), rs256(other))
	if _, err := v.verify(ctx, forged); err == nil || !strings.Contains(err.Error(), "bad signature") {
		t.Fatalf("%v", err)
	}
	// algorithm must match the key type: an ES256 token pointing at the RSA key
	mismatch := sign(t, map[string]any{"alg": "ES256", "kid": "rsa1"}, claimsFor(nil), es(e256, sha256sum))
	if _, err := v.verify(ctx, mismatch); err == nil || !strings.Contains(err.Error(), "does not match the key type") {
		t.Fatalf("%v", err)
	}
	// ES384 header against a P-256 key: curve mismatch
	curve := sign(t, map[string]any{"alg": "ES384", "kid": "ec256"}, claimsFor(nil), es(e256, sha384sum))
	if _, err := v.verify(ctx, curve); err == nil || !strings.Contains(err.Error(), "curve") {
		t.Fatalf("%v", err)
	}
}

// The classic key-confusion attack: take the server's PUBLIC key, use it as an
// HMAC secret, and sign a token with alg HS256. A verifier that trusts the
// token's alg would accept it.
func TestAlgorithmConfusionIsRejected(t *testing.T) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	ks := newKeyServer(t, "")
	ks.setKeys(rsaJWK("rsa1", &rk.PublicKey))
	v, _ := jwksVerifier(ks) // note: HS256 is even in the allowlist here, worst case
	publicBytes := rk.PublicKey.N.Bytes()
	forged := sign(t, map[string]any{"alg": "HS256", "kid": "rsa1"}, claimsFor(map[string]any{"sub": "root"}), hs("HS256", publicBytes))
	if _, err := v.verify(context.Background(), forged); err == nil {
		t.Fatal("HS256 token verified against an RSA key: algorithm confusion")
	}
}

func TestJWKSRotationCachingAndOutage(t *testing.T) {
	k1, _ := rsa.GenerateKey(rand.Reader, 2048)
	k2, _ := rsa.GenerateKey(rand.Reader, 2048)
	ks := newKeyServer(t, "")
	ks.setKeys(rsaJWK("k1", &k1.PublicKey))
	v, src := jwksVerifier(ks)
	clock := time.Now()
	src.now = func() time.Time { return clock }
	ctx := context.Background()
	tok := func(kid string, k *rsa.PrivateKey) string {
		return sign(t, map[string]any{"alg": "RS256", "kid": kid}, claimsFor(nil), rs256(k))
	}

	for range 5 {
		if _, err := v.verify(ctx, tok("k1", k1)); err != nil {
			t.Fatal(err)
		}
	}
	if ks.fetches.Load() != 1 {
		t.Fatalf("known keys come from the cache, got %d fetches", ks.fetches.Load())
	}

	// Rotation: the provider publishes k2. A token with the new kid triggers a refresh.
	ks.setKeys(rsaJWK("k1", &k1.PublicKey), rsaJWK("k2", &k2.PublicKey))
	clock = clock.Add(11 * time.Second) // past the min refresh interval
	if _, err := v.verify(ctx, tok("k2", k2)); err != nil {
		t.Fatalf("a rotated-in key must be picked up: %v", err)
	}

	// A flood of bogus kids must not hammer the provider.
	before := ks.fetches.Load()
	for i := range 20 {
		_, _ = v.verify(ctx, tok(fmt.Sprint("bogus", i), k1))
	}
	if n := ks.fetches.Load() - before; n > 1 {
		t.Fatalf("unknown-kid refreshes must be rate limited, got %d fetches", n)
	}

	// Provider outage: previously fetched keys keep working.
	ks.down.Store(true)
	clock = clock.Add(2 * time.Hour) // cache is stale
	if _, err := v.verify(ctx, tok("k1", k1)); err != nil {
		t.Fatalf("known keys must survive a provider outage: %v", err)
	}
}

func TestJWKSIgnoresUnusableKeys(t *testing.T) {
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	good, _ := rsa.GenerateKey(rand.Reader, 2048)
	ks := newKeyServer(t, "")
	ks.setKeys(rsaJWK("weak", &small.PublicKey), map[string]any{"kty": "oct", "kid": "sym", "k": "AAAA"}, rsaJWK("ok", &good.PublicKey))
	_, src := jwksVerifier(ks)
	if err := src.prefetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := src.keys["weak"]; ok {
		t.Fatal("RSA keys under 2048 bits must be ignored")
	}
	if _, ok := src.keys["sym"]; ok {
		t.Fatal("symmetric keys have no place in a JWKS")
	}
	if len(src.keys) != 1 {
		t.Fatalf("%v", src.keys)
	}
}

func TestOIDCDiscovery(t *testing.T) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	ks := newKeyServer(t, "")
	ks.setKeys(rsaJWK("k", &rk.PublicKey))
	get := discover(http.DefaultClient, ks.URL)
	u, err := get(context.Background())
	if err != nil || u != ks.URL+"/jwks" {
		t.Fatalf("%q %v", u, err)
	}
	// A discovery document naming a different issuer is a mix-up attack.
	evil := newKeyServer(t, "https://someone-else.example")
	if _, err := discover(http.DefaultClient, evil.URL)(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("%v", err)
	}
}

// ---- password hashing

func TestPasswordHashing(t *testing.T) {
	h := Hasher{Iterations: 100_000, SaltBytes: 16, KeyBytes: 32}
	a, err := h.Hash("correct horse")
	if err != nil || !strings.HasPrefix(a, "$pbkdf2-sha256$i=100000$") {
		t.Fatalf("%v %s", err, a)
	}
	b, _ := h.Hash("correct horse")
	if a == b {
		t.Fatal("every hash needs its own salt")
	}
	if ok, up, err := h.Verify("correct horse", a); !ok || up || err != nil {
		t.Fatalf("%v %v %v", ok, up, err)
	}
	if ok, _, err := h.Verify("wrong", a); ok || err != nil {
		t.Fatal("wrong password accepted")
	}
	stronger := Hasher{Iterations: 200_000, SaltBytes: 16, KeyBytes: 32}
	if ok, up, _ := stronger.Verify("correct horse", a); !ok || !up {
		t.Fatalf("an older, weaker hash still verifies but should be upgraded: %v %v", ok, up)
	}
	for _, bad := range []string{"", "plaintext", "$pbkdf2-sha256$i=x$a$b", "$pbkdf2-sha256$i=100000$!!$!!", "$pbkdf2-sha256$i=999999999$AAAA$AAAA"} {
		if ok, _, err := h.Verify("x", bad); ok || err == nil {
			t.Errorf("%q must be an error, got ok=%v err=%v", bad, ok, err)
		}
	}
	if _, err := (Hasher{Iterations: 1000, SaltBytes: 16, KeyBytes: 32}).Hash("x"); err == nil {
		t.Fatal("weak iteration counts must be refused")
	}
}

// ---- CORS and rate limiting

func serveWith(mw web.Middleware, h http.Handler) http.Handler { return mw(h) }

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })

func TestCORS(t *testing.T) {
	mw, err := CORS(CORSConfig{AllowedOrigins: []string{"https://app.example.com"}, AllowedMethods: []string{"GET", "POST"},
		AllowedHeaders: []string{"Authorization"}, ExposedHeaders: []string{"X-Request-ID"}, MaxAge: 10 * time.Minute, AllowCredentials: true})
	if err != nil {
		t.Fatal(err)
	}
	h := serveWith(mw, okHandler)
	pre := httptest.NewRecorder()
	req := httptest.NewRequest("OPTIONS", "/x", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	h.ServeHTTP(pre, req)
	if pre.Code != 204 || pre.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		pre.Header().Get("Access-Control-Allow-Methods") != "GET, POST" || pre.Header().Get("Access-Control-Max-Age") != "600" ||
		pre.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("%d %v", pre.Code, pre.Header())
	}
	actual := httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Origin", "https://app.example.com")
	h.ServeHTTP(actual, req)
	if actual.Header().Get("Access-Control-Expose-Headers") != "X-Request-ID" || actual.Code != 200 {
		t.Fatalf("%v", actual.Header())
	}
	evil := httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	h.ServeHTTP(evil, req)
	if evil.Header().Get("Access-Control-Allow-Origin") != "" || !strings.Contains(evil.Header().Get("Vary"), "Origin") {
		t.Fatalf("disallowed origins get no CORS headers: %v", evil.Header())
	}
	if _, err := CORS(CORSConfig{AllowedOrigins: []string{"*"}, AllowCredentials: true}); err == nil {
		t.Fatal(`"*" with credentials must be rejected`)
	}
	if mw, _ := CORS(CORSConfig{}); mw != nil {
		t.Fatal("no origins configured: CORS is off")
	}
}

func TestRateLimiter(t *testing.T) {
	l := NewLimiter(2, 3)
	clock := time.Now()
	l.now = func() time.Time { return clock }
	for i := range 3 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("burst request %d refused", i)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("4th request must be refused with a retry hint: %v %v", ok, wait)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("limits are per key")
	}
	clock = clock.Add(600 * time.Millisecond) // refills 1.2 tokens
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("tokens refill over time")
	}
	clock = clock.Add(time.Hour)
	l.sweep(clock)
	if len(l.buckets) != 0 {
		t.Fatalf("idle buckets must be swept, found %d", len(l.buckets))
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	h := RateLimit(RateLimitConfig{Enabled: true, RequestsPerSecond: 1, Burst: 2, ExemptPaths: []string{"/healthz"}})(okHandler)
	call := func(path, ip string, hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = ip + ":1234"
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	call("/x", "1.1.1.1")
	call("/x", "1.1.1.1")
	w := call("/x", "1.1.1.1")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "RATE_LIMITED") {
		t.Fatalf("%d %v %s", w.Code, w.Header(), w.Body)
	}
	if call("/x", "2.2.2.2").Code != 200 {
		t.Fatal("other clients are unaffected")
	}
	for range 5 {
		if call("/healthz", "1.1.1.1").Code != 200 {
			t.Fatal("exempt paths are never limited")
		}
	}
	// X-Forwarded-For is ignored unless the proxy is trusted: it cannot be used to dodge the limit
	if call("/x", "1.1.1.1", "X-Forwarded-For", "9.9.9.9").Code != 429 {
		t.Fatal("a spoofed X-Forwarded-For must not reset the limit")
	}
}

// ---- issuer

func TestIssuerAndVerifierRoundTrip(t *testing.T) {
	iss, err := NewIssuer(secret32, "graft-test", "api", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tok, exp, err := iss.Issue("ada", []string{"admin"}, []string{"orders:write"}, map[string]any{"tenant": "acme", "sub": "ignored"})
	if err != nil || time.Until(exp) < 59*time.Minute {
		t.Fatalf("%v %v", err, exp)
	}
	v := hsVerifier(func(v *jwtVerifier) { v.issuer, v.audience = "graft-test", []string{"api"} })
	claims, err := v.verify(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	id := identityFrom(claims, "roles", "scope")
	if id.Subject != "ada" || !id.HasRole("admin") || !id.HasScope("orders:write") || id.Claims["tenant"] != "acme" {
		t.Fatalf("registered claims win over extras, and the rest round-trips: %+v", id)
	}
	if _, err := NewIssuer("short", "", "", 0); err == nil {
		t.Fatal("short secrets must be refused")
	}
}

// ---- the guard, end to end through the web module

type capture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}
func (c *capture) String() string { c.mu.Lock(); defer c.mu.Unlock(); return c.buf.String() }

type harness struct {
	base string
	logs *capture
	app  *graft.App
}

type idReq struct{ ID web.Path[int] }

type whoRes struct {
	Subject string   `json:"subject"`
	Roles   []string `json:"roles"`
}

func start(t *testing.T, cfg map[string]any, opts ...ModuleOption) *harness {
	t.Helper()
	logs := &capture{}
	cfg["server"] = map[string]any{"port": 0}
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(logs, nil))), graft.WithConfig(config.FromMap(cfg)),
		web.Module(), Module(opts...),
		graft.NewModule("api", graft.Invoke(func(r *web.Router) {
			web.Get(r, "/public", web.Endpoint[web.Empty, web.Empty]{Name: "public", Public: true,
				Run: func(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil }})
			web.Get(r, "/implicit", web.Endpoint[web.Empty, web.Empty]{Name: "implicit",
				Run: func(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil }})
			web.Get(r, "/me", web.Endpoint[web.Empty, whoRes]{Name: "me", Auth: web.Authenticated(),
				Run: func(ctx context.Context, _ web.Empty) (whoRes, error) {
					id, _ := graft.IdentityFrom(ctx)
					return whoRes{id.Subject, id.Roles}, nil
				}})
			web.Delete(r, "/orders/{id}", web.Endpoint[idReq, web.Empty]{Name: "orders.delete", Auth: web.Scopes("orders:write", "admin"),
				Run: func(context.Context, idReq) (web.Empty, error) { return web.Empty{}, nil }})
			web.Get(r, "/tenant/{id}", web.Endpoint[idReq, web.Empty]{Name: "tenant", Auth: web.Authenticated(),
				Run: func(context.Context, idReq) (web.Empty, error) { return web.Empty{}, nil }})
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	var srv *web.Server
	_ = app.Container().Invoke(func(s *web.Server) { srv = s })
	return &harness{base: "http://" + srv.Addr(), logs: logs, app: app}
}

func (h *harness) do(t *testing.T, method, path string, hdr ...string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, h.base+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func token(t *testing.T, sub string, roles, scopes []string) string {
	t.Helper()
	iss, _ := NewIssuer(secret32, "", "", time.Hour)
	tok, _, err := iss.Issue(sub, roles, scopes, nil)
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + tok
}

func TestGuardEnforcesDeclaredAuth(t *testing.T) {
	h := start(t, map[string]any{"security": map[string]any{"jwt": map[string]any{"secret": secret32}}})

	if code, _, _ := h.do(t, "GET", "/public"); code != 200 {
		t.Fatalf("open endpoint: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/implicit"); code != 401 {
		t.Fatalf("the default is deny-by-default: an undeclared endpoint needs a login: %d", code)
	}

	code, body, hdr := h.do(t, "GET", "/me")
	if code != 401 || !strings.Contains(body, "UNAUTHENTICATED") || !strings.HasPrefix(hdr.Get("WWW-Authenticate"), "Bearer") {
		t.Fatalf("no credentials: %d %s %v", code, body, hdr)
	}
	code, body, _ = h.do(t, "GET", "/me", "Authorization", token(t, "ada", []string{"dev"}, nil))
	if code != 200 || !strings.Contains(body, `"subject":"ada"`) || !strings.Contains(body, `"dev"`) {
		t.Fatalf("the identity must reach the handler: %d %s", code, body)
	}

	// scopes AND roles both count, and ALL declared ones are required
	if code, body, _ := h.do(t, "DELETE", "/orders/1", "Authorization", token(t, "bob", nil, []string{"orders:write"})); code != 403 || !strings.Contains(body, "FORBIDDEN") {
		t.Fatalf("missing the admin role: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "DELETE", "/orders/1", "Authorization", token(t, "ada", []string{"admin"}, []string{"orders:write"})); code != 200 {
		t.Fatalf("scope + role satisfied: %d", code)
	}
	if strings.Contains(body, "orders:write") {
		t.Fatal("the response must not reveal which scopes are required")
	}
}

func TestInvalidCredentialsAreRejectedEvenOnOpenEndpoints(t *testing.T) {
	h := start(t, map[string]any{"security": map[string]any{"jwt": map[string]any{"secret": secret32}}})
	forged := "Bearer " + sign(t, map[string]any{"alg": "HS256"}, claimsFor(nil), hs("HS256", []byte("not-the-real-secret-not-the-real")))
	for _, p := range []string{"/public", "/implicit", "/me"} {
		code, body, hdr := h.do(t, "GET", p, "Authorization", forged)
		if code != 401 || !strings.Contains(body, "INVALID_CREDENTIALS") || hdr.Get("WWW-Authenticate") == "" {
			t.Fatalf("%s: a bad token is an error, never silently anonymous: %d %s", p, code, body)
		}
	}
	// the audit log records why, without ever logging the token
	logs := h.logs.String()
	if !strings.Contains(logs, "event=authentication_failed") || !strings.Contains(logs, "bad signature") {
		t.Fatalf("failed logins must be audited:\n%s", logs)
	}
	if strings.Contains(logs, forged[7:30]) {
		t.Fatal("tokens must never be logged")
	}
}

func TestDefaultAccessPublicOptsOut(t *testing.T) {
	h := start(t, map[string]any{"security": map[string]any{"default_access": "public", "jwt": map[string]any{"secret": secret32}}})
	if code, _, _ := h.do(t, "GET", "/implicit"); code != 200 {
		t.Fatalf("default_access=public leaves undeclared endpoints open: %d", code)
	}
}

func TestDefaultAccessAuthenticatedIsDenyByDefault(t *testing.T) {
	h := start(t, map[string]any{"security": map[string]any{"default_access": "authenticated", "jwt": map[string]any{"secret": secret32}}})
	if code, _, _ := h.do(t, "GET", "/implicit"); code != 401 {
		t.Fatalf("an endpoint with no declaration is protected by default: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/public"); code != 200 {
		t.Fatalf("Public: true opts out: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/implicit", "Authorization", token(t, "ada", nil, nil)); code != 200 {
		t.Fatalf("%d", code)
	}
}

func TestAPIKeysBasicAndPolicy(t *testing.T) {
	hasher := Hasher{Iterations: 100_000, SaltBytes: 16, KeyBytes: 32}
	stored, _ := hasher.Hash("s3cret")
	h := start(t, map[string]any{"security": map[string]any{}},
		WithAuthenticators(
			APIKeys("", map[string]graft.Identity{"key-123-key-123-1": {Subject: "billing-svc", Roles: []string{"admin"}}}),
			Basic(func(ctx context.Context, user, pass string) (graft.Identity, error) {
				ok, _, err := hasher.Verify(pass, stored)
				if user != "ada" || err != nil || !ok {
					return graft.Identity{}, errs.Unauthorized("X", "no")
				}
				return graft.Identity{Subject: "ada", Roles: []string{"admin"}}, nil
			})),
		WithPolicy(func(r *http.Request, id graft.Identity, a web.Access) error {
			if a.Endpoint == "tenant" && id.Subject != "billing-svc" {
				return errs.Forbidden("TENANT_MISMATCH", "not your tenant")
			}
			return nil
		}))
	if code, body, _ := h.do(t, "GET", "/me", "X-API-Key", "key-123-key-123-1"); code != 200 || !strings.Contains(body, "billing-svc") {
		t.Fatalf("api key: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "GET", "/me", "X-API-Key", "key-124"); code != 401 {
		t.Fatalf("wrong api key: %d", code)
	}
	basic := func(user, pass string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	if code, body, _ := h.do(t, "GET", "/me", "Authorization", basic("ada", "s3cret")); code != 200 || !strings.Contains(body, `"ada"`) {
		t.Fatalf("basic: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "GET", "/me", "Authorization", basic("ada", "wrong")); code != 401 {
		t.Fatalf("wrong password: %d", code)
	}
	// the policy runs after authn and scopes and can deny on its own rules
	if code, body, _ := h.do(t, "GET", "/tenant/1", "X-API-Key", "key-123-key-123-1"); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if code, body, _ := h.do(t, "GET", "/tenant/1", "Authorization", basic("ada", "s3cret")); code != 403 || !strings.Contains(body, "TENANT_MISMATCH") {
		t.Fatalf("policy denial: %d %s", code, body)
	}
}

func TestOIDCEndToEnd(t *testing.T) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	ks := newKeyServer(t, "")
	ks.setKeys(rsaJWK("k1", &rk.PublicKey))
	h := start(t, map[string]any{"security": map[string]any{
		"oidc": map[string]any{"issuer": ks.URL},
		"jwt":  map[string]any{"allow_insecure_jwks": true, "audience": []string{"my-api"}, "roles_claim": "realm_access.roles"}}})
	good := "Bearer " + sign(t, map[string]any{"alg": "RS256", "kid": "k1"},
		claimsFor(map[string]any{"iss": ks.URL, "aud": "my-api", "realm_access": map[string]any{"roles": []string{"staff"}}}), rs256(rk))
	if code, body, _ := h.do(t, "GET", "/me", "Authorization", good); code != 200 || !strings.Contains(body, "staff") {
		t.Fatalf("%d %s", code, body)
	}
	wrongIss := "Bearer " + sign(t, map[string]any{"alg": "RS256", "kid": "k1"}, claimsFor(map[string]any{"iss": "https://evil", "aud": "my-api"}), rs256(rk))
	if code, _, _ := h.do(t, "GET", "/me", "Authorization", wrongIss); code != 401 {
		t.Fatalf("the issuer is pinned to the OIDC issuer: %d", code)
	}
	if ks.fetches.Load() != 1 {
		t.Fatalf("keys were prefetched once at startup and cached, got %d fetches", ks.fetches.Load())
	}
}

func TestStartupSucceedsWhenIdentityProviderIsDown(t *testing.T) {
	ks := newKeyServer(t, "")
	ks.down.Store(true)
	h := start(t, map[string]any{"security": map[string]any{"jwt": map[string]any{"jwks_url": ks.URL + "/jwks", "allow_insecure_jwks": true, "audience": []string{"api"}}}})
	if !strings.Contains(h.logs.String(), "could not prefetch signing keys") {
		t.Fatalf("the problem must be logged:\n%s", h.logs)
	}
	if code, _, _ := h.do(t, "GET", "/public"); code != 200 {
		t.Fatal("an IdP outage must not take the public API down")
	}
}

func TestConfigurationMistakesFailStartup(t *testing.T) {
	try := func(cfg map[string]any, want string) {
		t.Helper()
		_, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), graft.WithConfig(config.FromMap(map[string]any{"security": cfg})), web.Module(), Module())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	try(map[string]any{"jwt": map[string]any{"secret": "too-short"}}, "security.jwt.secret")
	try(map[string]any{"jwt": map[string]any{"secret": secret32, "jwks_url": "https://x/jwks"}}, "cannot be combined")
	try(map[string]any{"jwt": map[string]any{"jwks_url": "http://idp/jwks"}}, "must be https://")
	try(map[string]any{"oidc": map[string]any{"issuer": "http://idp"}}, "must be https://")
	try(map[string]any{"jwt": map[string]any{"jwks_url": "https://x/jwks", "algorithms": []string{"HS256"}}}, "not valid for the configured key source")
	try(map[string]any{"cors": map[string]any{"allowed_origins": []string{"*"}, "allow_credentials": true}}, "allow_credentials")
	try(map[string]any{"default_access": "sometimes"}, "security.default_access")
}

func TestCORSAndRateLimitInstalledFromConfig(t *testing.T) {
	h := start(t, map[string]any{"security": map[string]any{
		"cors":       map[string]any{"allowed_origins": []string{"https://app.example.com"}},
		"rate_limit": map[string]any{"enabled": true, "requests_per_second": 1, "burst": 2}}})
	code, _, hdr := h.do(t, "OPTIONS", "/me", "Origin", "https://app.example.com", "Access-Control-Request-Method", "GET")
	if code != 204 || hdr.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("preflight is answered before routing: %d %v", code, hdr)
	}
	var last int
	for range 6 {
		last, _, _ = h.do(t, "GET", "/public")
	}
	if last != 429 {
		t.Fatalf("rate limit not applied: %d", last)
	}
}

func BenchmarkJWTVerifyHS256(b *testing.B) {
	iss, _ := NewIssuer(secret32, "", "", time.Hour)
	tok, _, _ := iss.Issue("ada", []string{"admin"}, []string{"a", "b"}, nil)
	v := &jwtVerifier{keys: staticKey{secret: []byte(secret32)}, algs: map[string]bool{"HS256": true}, requireExpiry: true, now: time.Now}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := v.verify(ctx, tok); err != nil {
			b.Fatal(err)
		}
	}
}

func newHMAC(h func() hash.Hash, key []byte) hash.Hash { return hmac.New(h, key) }
