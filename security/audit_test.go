package security

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"github.com/Octophyn/graft"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gatedKeys serves a JWKS whose responses can be held back, to observe what the
// verifier does while a fetch is slow.
type gatedKeys struct {
	*httptest.Server
	mu      sync.Mutex
	keys    []map[string]any
	gate    chan struct{} // when non-nil, responses wait for it to close
	fetches atomic.Int32
}

func newGatedKeys(t *testing.T, keys ...map[string]any) *gatedKeys {
	g := &gatedKeys{keys: keys}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.fetches.Add(1)
		g.mu.Lock()
		gate, keys := g.gate, g.keys
		g.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *gatedKeys) hold() chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gate = make(chan struct{})
	return g.gate
}

func (g *gatedKeys) publish(keys ...map[string]any) { g.mu.Lock(); g.keys = keys; g.mu.Unlock() }

func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

func TestASlowKeyFetchDoesNotBlockAuthentication(t *testing.T) {
	k1, _ := rsa.GenerateKey(rand.Reader, 2048)
	k2, _ := rsa.GenerateKey(rand.Reader, 2048)
	gk := newGatedKeys(t, rsaJWK("k1", &k1.PublicKey))
	src := newJWKS(func(context.Context) (string, error) { return gk.URL, nil }, nil)
	v := &jwtVerifier{keys: src, requireExpiry: true, now: time.Now, leeway: time.Second, algs: map[string]bool{"RS256": true}}
	clock := time.Now()
	src.now = func() time.Time { return clock }
	tok := func(kid string, k *rsa.PrivateKey) string {
		return sign(t, map[string]any{"alg": "RS256", "kid": kid}, claimsFor(nil), rs256(k))
	}
	if err := src.prefetch(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The provider becomes slow and a token with an unknown key id arrives.
	gate := gk.hold()
	gk.publish(rsaJWK("k1", &k1.PublicKey), rsaJWK("k2", &k2.PublicKey))
	clock = clock.Add(11 * time.Second)
	unknown := make(chan error, 1)
	go func() { _, err := v.verify(context.Background(), tok("k2", k2)); unknown <- err }()
	deadline := time.Now().Add(2 * time.Second)
	for gk.fetches.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Everyone else is not held up by it: a flood of unknown ids must not stall logins.
	within(t, 500*time.Millisecond, "verifying a token with a known key while a fetch is in flight", func() {
		for range 50 {
			if _, err := v.verify(context.Background(), tok("k1", k1)); err != nil {
				t.Error(err)
			}
		}
	})
	select {
	case <-unknown:
		t.Fatal("the unknown key id must wait for the fetch")
	default:
	}
	close(gate)
	if err := <-unknown; err != nil {
		t.Fatalf("once the provider answers, the rotated-in key is accepted: %v", err)
	}
}

func TestUnknownKeyIDsShareOneFetchAndCancellationIsPrivate(t *testing.T) {
	k1, _ := rsa.GenerateKey(rand.Reader, 2048)
	k2, _ := rsa.GenerateKey(rand.Reader, 2048)
	gk := newGatedKeys(t, rsaJWK("k1", &k1.PublicKey))
	src := newJWKS(func(context.Context) (string, error) { return gk.URL, nil }, nil)
	v := &jwtVerifier{keys: src, requireExpiry: true, now: time.Now, leeway: time.Second, algs: map[string]bool{"RS256": true}}
	clock := time.Now()
	src.now = func() time.Time { return clock }
	_ = src.prefetch(context.Background())
	before := gk.fetches.Load()

	gate := gk.hold()
	gk.publish(rsaJWK("k1", &k1.PublicKey), rsaJWK("k2", &k2.PublicKey))
	clock = clock.Add(11 * time.Second)
	tok := sign(t, map[string]any{"alg": "RS256", "kid": "k2"}, claimsFor(nil), rs256(k2))

	cancelled, cancel := context.WithCancel(context.Background())
	results := make(chan error, 12)
	for i := range 12 {
		ctx := context.Background()
		if i == 0 {
			ctx = cancelled
		}
		go func() { _, err := v.verify(ctx, tok); results <- err }()
	}
	time.Sleep(100 * time.Millisecond)
	cancel() // one waiter gives up
	if err := <-results; err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("the caller that cancelled sees its own cancellation: %v", err)
	}
	close(gate)
	for range 11 {
		if err := <-results; err != nil {
			t.Fatalf("one waiter giving up must not abort the shared fetch for the others: %v", err)
		}
	}
	if n := gk.fetches.Load() - before; n != 1 {
		t.Fatalf("twelve concurrent unknown key ids must cost one fetch, not %d", n)
	}
}

func TestAStaleKeyIsServedImmediatelyWhileRefreshing(t *testing.T) {
	k1, _ := rsa.GenerateKey(rand.Reader, 2048)
	gk := newGatedKeys(t, rsaJWK("k1", &k1.PublicKey))
	src := newJWKS(func(context.Context) (string, error) { return gk.URL, nil }, nil)
	v := &jwtVerifier{keys: src, requireExpiry: true, now: time.Now, leeway: time.Second, algs: map[string]bool{"RS256": true}}
	clock := time.Now()
	src.now = func() time.Time { return clock }
	_ = src.prefetch(context.Background())
	gate := gk.hold()
	clock = clock.Add(2 * time.Hour) // the cache is stale
	tok := sign(t, map[string]any{"alg": "RS256", "kid": "k1"}, claimsFor(nil), rs256(k1))
	within(t, 500*time.Millisecond, "a stale-but-known key", func() {
		if _, err := v.verify(context.Background(), tok); err != nil {
			t.Error(err)
		}
	})
	close(gate)
}

// ---- token hardening

func TestOversizedTokensAreRejectedBeforeParsing(t *testing.T) {
	v := hsVerifier(nil)
	huge := strings.Repeat("a", maxTokenBytes+1)
	_, err := v.verify(context.Background(), huge+"."+huge+"."+huge)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("%v", err)
	}
}

func TestImpossibleTimeClaimsAreRejected(t *testing.T) {
	v := hsVerifier(nil)
	key := []byte(secret32)
	for name, claims := range map[string]map[string]any{
		"an absurdly large exp":   {"exp": 1e300},
		"an exp past year 9999":   {"exp": float64(maxClaimTime) + 1},
		"a huge negative nbf":     {"exp": float64(time.Now().Add(time.Hour).Unix()), "nbf": -1e300},
		"an exp that wraps int64": {"exp": 9.3e18},
	} {
		tok := sign(t, map[string]any{"alg": "HS256"}, claims, hs("HS256", key))
		if _, err := v.verify(context.Background(), tok); err == nil || !strings.Contains(err.Error(), "not a valid time") {
			t.Errorf("%s must be rejected as an invalid claim: %v", name, err)
		}
	}
	good := sign(t, map[string]any{"alg": "HS256"}, map[string]any{"exp": float64(time.Now().Add(time.Hour).Unix())}, hs("HS256", key))
	if _, err := v.verify(context.Background(), good); err != nil {
		t.Fatalf("a normal token still passes: %v", err)
	}
}

func TestShortRSAKeysNeverVerify(t *testing.T) {
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	v := &jwtVerifier{keys: staticKey{pub: &small.PublicKey}, requireExpiry: true, now: time.Now, algs: map[string]bool{"RS256": true}}
	tok := sign(t, map[string]any{"alg": "RS256"}, claimsFor(nil), rs256(small))
	_, err := v.verify(context.Background(), tok)
	if err == nil || !strings.Contains(err.Error(), "shorter than 2048") {
		t.Fatalf("a 1024-bit key can be factored, so its signatures prove nothing: %v", err)
	}
	ok, _ := rsa.GenerateKey(rand.Reader, 2048)
	v.keys = staticKey{pub: &ok.PublicKey}
	if _, err := v.verify(context.Background(), sign(t, map[string]any{"alg": "RS256"}, claimsFor(nil), rs256(ok))); err != nil {
		t.Fatal(err)
	}
	_ = fmt.Sprint
}

func TestAJWKSSourceNeedsAnAudience(t *testing.T) {
	try := func(cfg map[string]any) error {
		_, _, err := buildVerifier(Config{JWT: jwtCfg(cfg)}, nil)
		return err
	}
	err := try(map[string]any{"jwks_url": "https://idp/jwks"})
	if err == nil || !strings.Contains(err.Error(), "jwt.audience is required") {
		t.Fatalf("without an audience, a token issued to another application of the same provider would be accepted: %v", err)
	}
	if err := try(map[string]any{"jwks_url": "https://idp/jwks", "audience": []string{"my-api"}}); err != nil {
		t.Fatalf("%v", err)
	}
	if err := try(map[string]any{"jwks_url": "https://idp/jwks", "allow_any_audience": true}); err != nil {
		t.Fatalf("an explicit opt-out is allowed: %v", err)
	}
	if err := try(map[string]any{"secret": secret32}); err != nil {
		t.Fatalf("a shared-secret setup has no third-party provider to confuse: %v", err)
	}
}

func TestWeakAPIKeysAreRefusedAtStartup(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "shorter than") {
			t.Fatalf("a short key must panic with an explanation, got %v", r)
		}
	}()
	APIKeys("", map[string]graft.Identity{"letmein": {Subject: "x"}})
}

func TestLongAPIKeysWork(t *testing.T) {
	a := APIKeys("X-Key", map[string]graft.Identity{strings.Repeat("k", MinAPIKeyLength): {Subject: "svc"}})
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Key", strings.Repeat("k", MinAPIKeyLength))
	if id, ok, err := a.Authenticate(r); err != nil || !ok || id.Subject != "svc" {
		t.Fatalf("%v %v %v", id, ok, err)
	}
}

// jwtCfg builds a JWTConfig from the keys a test cares about, with the defaults a
// loaded configuration would have.
func jwtCfg(m map[string]any) JWTConfig {
	c := JWTConfig{Leeway: 30 * time.Second, RolesClaim: "roles", ScopesClaim: "scope", RequireExpiry: true}
	if v, ok := m["jwks_url"].(string); ok {
		c.JWKSURL = v
	}
	if v, ok := m["secret"].(string); ok {
		c.Secret = v
	}
	if v, ok := m["audience"].([]string); ok {
		c.Audience = v
	}
	if v, ok := m["allow_any_audience"].(bool); ok {
		c.AllowAnyAudience = v
	}
	return c
}

func TestClientIPBehindProxiesCannotBeSpoofed(t *testing.T) {
	ip := func(trust bool, hops int, remote string, xff ...string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return clientIP(r, trust, hops)
	}
	// One proxy that appends the address it saw: the client controls everything to the left.
	if got := ip(true, 1, "10.0.0.1:5000", "6.6.6.6, 203.0.113.9"); got != "203.0.113.9" {
		t.Fatalf("the entry the trusted proxy added is the client, not the one the client wrote: %s", got)
	}
	if got := ip(true, 1, "10.0.0.1:5000", "203.0.113.9"); got != "203.0.113.9" {
		t.Fatalf("a proxy that overwrites the header works too: %s", got)
	}
	// Two trusted proxies in front: the client is one entry further left.
	if got := ip(true, 2, "10.0.0.1:5000", "6.6.6.6, 203.0.113.9, 10.0.0.7"); got != "203.0.113.9" {
		t.Fatalf("%s", got)
	}
	// Repeated header lines count as one list.
	if got := ip(true, 1, "10.0.0.1:5000", "6.6.6.6", "203.0.113.9"); got != "203.0.113.9" {
		t.Fatalf("%s", got)
	}
	// Garbage, or fewer entries than trusted hops: the connection's own address.
	for name, got := range map[string]string{
		"not an address":  ip(true, 1, "10.0.0.1:5000", "6.6.6.6, not-an-ip"),
		"too few entries": ip(true, 3, "10.0.0.1:5000", "203.0.113.9"),
		"no header":       ip(true, 1, "10.0.0.1:5000"),
		"not trusted":     ip(false, 1, "10.0.0.1:5000", "6.6.6.6"),
	} {
		if got != "10.0.0.1" {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := ip(true, 1, "[::ffff:10.0.0.1]:5000", "::ffff:203.0.113.9"); got != "203.0.113.9" {
		t.Fatalf("IPv4-mapped addresses are the IPv4 address: %s", got)
	}
}

func TestIPv6ClientsAreCountedByTheir64(t *testing.T) {
	if rateKey("2001:db8:1:2::1") != rateKey("2001:db8:1:2:ffff:ffff:ffff:ffff") {
		t.Fatal("one /64 is one client: rotating addresses inside it must not reset the limit")
	}
	if rateKey("2001:db8:1:2::1") == rateKey("2001:db8:1:3::1") {
		t.Fatal("different /64s are different clients")
	}
	if rateKey("203.0.113.9") != "203.0.113.9" || rateKey("garbage") != "garbage" {
		t.Fatal("IPv4 and unparseable keys are unchanged")
	}
	h := RateLimit(RateLimitConfig{Enabled: true, RequestsPerSecond: 0.001, Burst: 1})(okHandler)
	call := func(remote string) int {
		r := httptest.NewRequest("GET", "/x", nil)
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if call("[2001:db8:9:9::1]:1") != 200 || call("[2001:db8:9:9::2]:1") != 429 {
		t.Fatal("a second address in the same /64 shares the first one's bucket")
	}
}

func TestSpoofedForwardedForDoesNotDodgeTheLimiterBehindAProxy(t *testing.T) {
	h := RateLimit(RateLimitConfig{Enabled: true, RequestsPerSecond: 0.001, Burst: 2, TrustProxyHeader: true, ProxyHops: 1})(okHandler)
	call := func(xff string) int {
		r := httptest.NewRequest("GET", "/x", nil)
		r.RemoteAddr = "10.0.0.1:1"
		r.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	// the proxy appended the real client (203.0.113.9); the attacker prepends a new fake each time
	codes := []int{}
	for i := range 5 {
		codes = append(codes, call(fmt.Sprintf("198.51.100.%d, 203.0.113.9", i)))
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != 429 || codes[4] != 429 {
		t.Fatalf("changing the leftmost entry must not give a fresh allowance: %v", codes)
	}
}

func TestCORSAlwaysVariesOnOrigin(t *testing.T) {
	mw, _ := CORS(CORSConfig{AllowedOrigins: []string{"https://app.example.com"}})
	w := httptest.NewRecorder()
	mw(okHandler).ServeHTTP(w, httptest.NewRequest("GET", "/", nil)) // no Origin header at all
	if !strings.Contains(w.Header().Get("Vary"), "Origin") {
		t.Fatal("a response that was not CORS-processed must not be cached as the answer for every origin")
	}
}
