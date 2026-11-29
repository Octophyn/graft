package security

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

func req(remote string, hdr map[string]string) *http.Request {
	r := httptest.NewRequest("GET", "/x", nil)
	r.RemoteAddr = remote
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

func TestPreAuthenticated(t *testing.T) {
	a, err := PreAuthenticated(PreAuthConfig{TrustedProxies: []string{"10.0.0.0/8", "::1"}, RolesHeader: "X-Roles", Strip: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := a.Authenticate(req("1.2.3.4:5", nil)); ok || err != nil {
		t.Fatalf("no header: ok=%v err=%v", ok, err)
	}
	id, ok, err := a.Authenticate(req("10.1.2.3:9", map[string]string{"X-Authenticated-User": "ann", "X-Roles": "admin, dev"}))
	if err != nil || !ok || id.Subject != "ann" || !id.HasRole("dev") {
		t.Fatalf("trusted: %+v ok=%v err=%v", id, ok, err)
	}
	if _, ok, err := a.Authenticate(req("8.8.8.8:9", map[string]string{"X-Authenticated-User": "root"})); !ok || err == nil {
		t.Fatalf("forged header must be rejected, got ok=%v err=%v", ok, err)
	}
	if _, ok, err := a.Authenticate(req("[::1]:80", map[string]string{"X-Authenticated-User": "v6"})); !ok || err != nil {
		t.Fatalf("v6 trusted: %v %v", ok, err)
	}
	for _, bad := range [][]string{nil, {"0.0.0.0/0"}, {"::/0"}, {"10.0.0.1", "not-an-ip"}} {
		if _, err := PreAuthenticated(PreAuthConfig{TrustedProxies: bad}); err == nil {
			t.Errorf("trusted proxies %v must be refused", bad)
		}
	}
}

func testCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	c, _ := x509.ParseCertificate(der)
	return c, k
}

func leaf(t *testing.T, ca *x509.Certificate, ck *ecdsa.PrivateKey, cn string) *x509.Certificate {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, ca, &k.PublicKey, ck)
	c, _ := x509.ParseCertificate(der)
	return c
}

func TestClientCert(t *testing.T) {
	ca, ck := testCA(t)
	l := leaf(t, ca, ck, "svc-a")
	a, err := ClientCert(ClientCertConfig{})
	if err != nil {
		t.Fatal(err)
	}
	r := req("1.1.1.1:1", nil)
	if _, ok, _ := a.Authenticate(r); ok {
		t.Fatal("no TLS must be no credentials")
	}
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{l}}
	if _, ok, err := a.Authenticate(r); !ok || err == nil {
		t.Fatal("unverified cert must be rejected")
	}
	r.TLS.VerifiedChains = [][]*x509.Certificate{{l, ca}}
	id, ok, err := a.Authenticate(r)
	if err != nil || !ok || id.Subject != "svc-a" {
		t.Fatalf("verified: %+v %v %v", id, ok, err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(ca)
	h, err := ClientCert(ClientCertConfig{Header: "X-Cert", TrustedProxies: []string{"10.0.0.1"}, Roots: pool})
	if err != nil {
		t.Fatal(err)
	}
	rawPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: l.Raw}))
	pemStr := url.QueryEscape(rawPEM)
	// nginx-style escaping: %20 for spaces, %2B for '+', everything else as is
	nginx := strings.NewReplacer("%", "%25", " ", "%20", "+", "%2B", "\n", "%0A", "/", "%2F", "=", "%3D").Replace(rawPEM)
	for name, v := range map[string]string{"form-escaped": pemStr, "nginx-escaped": nginx} {
		id, ok, err = h.Authenticate(req("10.0.0.1:5", map[string]string{"X-Cert": v}))
		if err != nil || !ok || id.Subject != "svc-a" {
			t.Fatalf("header (%s): %+v %v %v", name, id, ok, err)
		}
	}
	if _, err := ClientCert(ClientCertConfig{Header: "X-Cert"}); err == nil {
		t.Fatal("a header without trusted proxies and roots must be refused")
	}
	if _, ok, err := h.Authenticate(req("9.9.9.9:5", map[string]string{"X-Cert": pemStr})); !ok || err == nil {
		t.Fatal("header from untrusted peer must be rejected")
	}
	other, ok2 := testCA(t)
	bad := url.QueryEscape(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf(t, other, ok2, "evil").Raw})))
	if _, ok, err := h.Authenticate(req("10.0.0.1:5", map[string]string{"X-Cert": bad})); !ok || err == nil {
		t.Fatal("cert from another CA must be rejected")
	}
}

func TestIntrospection(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if u, p, _ := r.BasicAuth(); u != "svc" || p != "pw" {
			w.WriteHeader(401)
			return
		}
		r.ParseForm()
		switch r.Form.Get("token") {
		case "good":
			json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "u1", "scope": "orders:read orders:write", "roles": []string{"admin"}, "aud": "api", "exp": time.Now().Add(time.Hour).Unix()})
		case "wrongaud":
			json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "u1", "aud": "other"})
		case "future":
			json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "u1", "aud": "api", "nbf": time.Now().Add(time.Hour).Unix()})
		case "broken":
			w.WriteHeader(500)
		default:
			json.NewEncoder(w).Encode(map[string]any{"active": false})
		}
	}))
	defer srv.Close()
	a, err := Introspection(IntrospectionConfig{URL: srv.URL, ClientID: "svc", ClientSecret: "pw", Audience: "api", AllowInsecure: true, SkipJWTShaped: true})
	if err != nil {
		t.Fatal(err)
	}
	bearer := func(tok string) *http.Request {
		return req("1.1.1.1:1", map[string]string{"Authorization": "Bearer " + tok})
	}
	id, ok, err := a.Authenticate(bearer("good"))
	if err != nil || !ok || id.Subject != "u1" || !id.HasScope("orders:write") || !id.HasRole("admin") {
		t.Fatalf("good: %+v %v %v", id, ok, err)
	}
	a.Authenticate(bearer("good"))
	if calls.Load() != 1 {
		t.Fatalf("second call should be cached, provider calls=%d", calls.Load())
	}
	for _, tok := range []string{"revoked", "wrongaud", "future"} {
		if _, ok, err := a.Authenticate(bearer(tok)); !ok || err == nil || errors.As(err, new(unavailableErr)) {
			t.Fatalf("%s must be rejected as invalid: %v", tok, err)
		}
	}
	if _, ok, err := a.Authenticate(bearer("broken")); !ok || !errors.As(err, new(unavailableErr)) {
		t.Fatalf("a provider error is unavailable, not invalid: %v", err)
	}
	if _, ok, _ := a.Authenticate(bearer("a.b.c")); ok {
		t.Fatal("JWT-shaped token must be skipped")
	}
	if _, ok, _ := a.Authenticate(req("1.1.1.1:1", nil)); ok {
		t.Fatal("no header means no credentials")
	}
	srv.Close()
	if _, ok, err := a.Authenticate(bearer("newtoken")); !ok || !errors.As(err, new(unavailableErr)) {
		t.Fatalf("unreachable provider must fail closed as unavailable: %v", err)
	}
	if _, err := Introspection(IntrospectionConfig{URL: "http://x", ClientID: "c"}); err == nil {
		t.Fatal("http url must be refused")
	}
}

type fakeHash struct{ prefix string }

func (f fakeHash) Hash(p string) (string, error) { return f.prefix + p, nil }
func (f fakeHash) Supports(s string) bool        { return strings.HasPrefix(s, f.prefix) }
func (f fakeHash) Verify(p, s string) (bool, bool, error) {
	return s == f.prefix+p, false, nil
}

func TestDelegatingEncoder(t *testing.T) {
	d := NewDelegatingEncoder(fakeHash{"new:"}, fakeHash{"old:"}, Hasher{Iterations: 100_000, SaltBytes: 16, KeyBytes: 32})
	if ok, rehash, err := d.Verify("pw", "new:pw"); !ok || rehash || err != nil {
		t.Fatalf("primary: %v %v %v", ok, rehash, err)
	}
	if ok, rehash, _ := d.Verify("pw", "old:pw"); !ok || !rehash {
		t.Fatalf("legacy must verify and ask for rehash: %v %v", ok, rehash)
	}
	if ok, _, _ := d.Verify("bad", "old:pw"); ok {
		t.Fatal("wrong password accepted")
	}
	if _, _, err := d.Verify("pw", "zzz"); err == nil {
		t.Fatal("unknown format must error")
	}
	h, _ := Hasher{Iterations: 100_000, SaltBytes: 16, KeyBytes: 32}.Hash("pw")
	if ok, _, err := d.Verify("pw", h); !ok || err != nil {
		t.Fatalf("pbkdf2: %v %v", ok, err)
	}
	var _ PasswordEncoder = Hasher{}
}

func TestSessionLimitAndEndAll(t *testing.T) {
	s, err := NewSessions(SessionConfig{Enabled: true, CookieName: "sid", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, MaxSessions: 2}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id := graft.Identity{Subject: "ann"}
	var cookies []*http.Cookie
	for i := 0; i < 3; i++ {
		c, _, err := s.Start(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		cookies = append(cookies, c)
		time.Sleep(2 * time.Millisecond)
	}
	list, _ := s.store.(SubjectSessionStore).SessionsOf(ctx, "ann")
	if len(list) != 2 {
		t.Fatalf("limit 2 kept %d sessions", len(list))
	}
	use := func(c *http.Cookie) bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(c)
		_, ok, _ := s.Authenticator().Authenticate(r)
		return ok
	}
	if use(cookies[0]) || !use(cookies[1]) || !use(cookies[2]) {
		t.Fatal("the oldest session should be the one ended")
	}
	s.Start(ctx, graft.Identity{Subject: "bob"})
	n, err := s.EndAll(ctx, "ann")
	if err != nil || n != 2 || use(cookies[2]) {
		t.Fatalf("EndAll: n=%d err=%v", n, err)
	}
	if l, _ := s.store.(SubjectSessionStore).SessionsOf(ctx, "bob"); len(l) != 1 {
		t.Fatal("EndAll touched another subject")
	}
	if _, err := NewSessions(SessionConfig{CookieName: "sid", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour, MaxSessions: 1}, plainStore{}, nil); err == nil {
		t.Fatal("max_sessions with a store that cannot list must fail")
	}
}

type plainStore struct{ SessionStore }

// sliceEncoder is not comparable: DelegatingEncoder must not compare encoders.
type sliceEncoder struct{ prefixes []string }

func (s sliceEncoder) Hash(p string) (string, error) { return s.prefixes[0] + p, nil }
func (s sliceEncoder) Verify(p, stored string) (bool, bool, error) {
	return stored == s.prefixes[0]+p, false, nil
}
func (s sliceEncoder) Supports(stored string) bool { return strings.HasPrefix(stored, s.prefixes[0]) }

func TestDelegatingEncoderWithUncomparableEncoders(t *testing.T) {
	d := NewDelegatingEncoder(sliceEncoder{[]string{"$new$"}}, sliceEncoder{[]string{"$old$"}})
	if ok, rehash, err := d.Verify("pw", "$old$pw"); !ok || !rehash || err != nil {
		t.Fatalf("old: %v %v %v", ok, rehash, err)
	}
	if ok, rehash, err := d.Verify("pw", "$new$pw"); !ok || rehash || err != nil {
		t.Fatalf("new: %v %v %v", ok, rehash, err)
	}
}

func TestHasherRejectsHugeStoredKeys(t *testing.T) {
	huge := hashPrefix + "i=100000$" + base64.RawStdEncoding.EncodeToString([]byte("saltsalt")) + "$" + base64.RawStdEncoding.EncodeToString(make([]byte, 1<<16))
	if _, _, err := DefaultHasher.Verify("pw", huge); err == nil {
		t.Fatal("a stored hash asking for a 64 KiB key must be refused")
	}
}
