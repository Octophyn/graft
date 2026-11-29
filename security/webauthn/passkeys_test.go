package webauthn

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

const (
	rpID   = "app.test"
	origin = "https://app.test"
	apiKey = "0123456789abcdef0123456789abcdef"
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// authenticator is a software passkey: enough of CTAP to register and sign in.
type authenticator struct {
	key     *ecdsa.PrivateKey
	credID  []byte
	counter uint32
}

func newAuthenticator() *authenticator {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	id := make([]byte, 32)
	rand.Read(id)
	return &authenticator{key: k, credID: id}
}

func rpHash() []byte { h := sha256.Sum256([]byte(rpID)); return h[:] }

func (a *authenticator) clientData(typ, challenge, org string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": org, "crossOrigin": false})
	return b
}

func (a *authenticator) registration(challenge string) []byte {
	x, y := a.key.PublicKey.X.FillBytes(make([]byte, 32)), a.key.PublicKey.Y.FillBytes(make([]byte, 32))
	cose := append([]byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}, x...)
	cose = append(cose, 0x22, 0x58, 0x20)
	cose = append(cose, y...)
	auth := append([]byte{}, rpHash()...)
	auth = append(auth, 0x45) // user present, user verified, attested credential data
	auth = binary.BigEndian.AppendUint32(auth, 0)
	auth = append(auth, make([]byte, 16)...)
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(a.credID)))
	auth = append(auth, a.credID...)
	auth = append(auth, cose...)
	obj := []byte{0xa3, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x67, 'a', 't', 't', 'S', 't', 'm', 't', 0xa0, 0x68, 'a', 'u', 't', 'h', 'D', 'a', 't', 'a', 0x59}
	obj = binary.BigEndian.AppendUint16(obj, uint16(len(auth)))
	obj = append(obj, auth...)
	cd := a.clientData("webauthn.create", challenge, origin)
	body, _ := json.Marshal(map[string]any{"id": b64(a.credID), "rawId": b64(a.credID), "type": "public-key",
		"response": map[string]string{"clientDataJSON": b64(cd), "attestationObject": b64(obj)}})
	return body
}

func (a *authenticator) assertion(challenge string, handle []byte, counter uint32, org string) []byte {
	auth := append([]byte{}, rpHash()...)
	auth = append(auth, 0x05)
	auth = binary.BigEndian.AppendUint32(auth, counter)
	cd := a.clientData("webauthn.get", challenge, org)
	h := sha256.Sum256(cd)
	sum := sha256.Sum256(append(append([]byte{}, auth...), h[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, a.key, sum[:])
	body, _ := json.Marshal(map[string]any{"id": b64(a.credID), "rawId": b64(a.credID), "type": "public-key",
		"response": map[string]string{"clientDataJSON": b64(cd), "authenticatorData": b64(auth), "signature": b64(sig), "userHandle": b64(handle)}})
	return body
}

type env struct {
	r     *web.Router
	store *MemoryStore
	sess  *security.Sessions
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store := NewMemoryStore()
	sess, _ := security.NewSessions(security.SessionConfig{Enabled: true, CookieName: "sid", IdleTimeout: time.Hour, AbsoluteTimeout: time.Hour}, nil, nil)
	pk, err := New(Config{RPID: rpID, RPName: "App", Origins: []string{origin}, StateKey: bytes.Repeat([]byte("k"), 32),
		Store: store, Establisher: security.SessionEstablisher(sess), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	router := web.NewRouter()
	keys := map[string]graft.Identity{apiKey: {Subject: "ann", Claims: map[string]any{"email": "ann@app.test"}}}
	_, err = security.New(security.Config{DefaultAccess: "authenticated"}, slog.New(slog.DiscardHandler), router,
		security.WithAuthenticators(security.APIKeys("", keys)), security.WithFlows(pk))
	if err != nil {
		t.Fatal(err)
	}
	return &env{router, store, sess}
}

func (e *env) post(path string, body []byte, signedIn bool, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if signedIn {
		req.Header.Set("X-API-Key", apiKey)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.router().ServeHTTP(rec, req)
	return rec
}

func (e *env) router() *web.Router { return e.r }

func challengeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var o web.Envelope[struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}]
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil || o.Data.PublicKey.Challenge == "" {
		t.Fatalf("no challenge in %s (%d)", rec.Body, rec.Code)
	}
	return o.Data.PublicKey.Challenge
}

func (e *env) register(t *testing.T, a *authenticator) {
	t.Helper()
	rec := e.post("/webauthn/register/begin", nil, true)
	if rec.Code != 200 {
		t.Fatalf("register begin: %d %s", rec.Code, rec.Body)
	}
	fin := e.post("/webauthn/register/finish", a.registration(challengeOf(t, rec)), true, rec.Result().Cookies()...)
	if fin.Code != 201 {
		t.Fatalf("register finish: %d %s", fin.Code, fin.Body)
	}
}

func TestPasskeyRegisterAndLogin(t *testing.T) {
	e := newEnv(t)
	a := newAuthenticator()
	e.register(t, a)
	acct, ok, _ := e.store.AccountBySubject(t.Context(), "ann")
	if !ok || len(acct.Handle) != 64 {
		t.Fatalf("account: %+v ok=%v", acct, ok)
	}

	begin := e.post("/webauthn/login/begin", nil, false)
	if begin.Code != 200 {
		t.Fatalf("login begin: %d", begin.Code)
	}
	fin := e.post("/webauthn/login/finish", a.assertion(challengeOf(t, begin), acct.Handle, 1, origin), false, begin.Result().Cookies()...)
	if fin.Code != 200 {
		t.Fatalf("login finish: %d %s", fin.Code, fin.Body)
	}
	var sid *http.Cookie
	for _, c := range fin.Result().Cookies() {
		if c.Name == "sid" {
			sid = c
		}
	}
	if sid == nil {
		t.Fatal("no session after passkey login")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(sid)
	id, ok, _ := e.sess.Authenticator().Authenticate(r)
	if !ok || id.Subject != "ann" {
		t.Fatalf("identity %+v", id)
	}
	creds, _ := e.store.Credentials(t.Context(), acct.Handle)
	if len(creds) != 1 || creds[0].Authenticator.SignCount != 1 {
		t.Fatalf("sign count not stored: %+v", creds)
	}
}

func TestPasskeyRejections(t *testing.T) {
	e := newEnv(t)
	a := newAuthenticator()
	if rec := e.post("/webauthn/register/begin", nil, false); rec.Code != 401 {
		t.Fatalf("registration needs a signed-in user, got %d", rec.Code)
	}
	e.register(t, a)
	acct, _, _ := e.store.AccountBySubject(t.Context(), "ann")

	try := func(mutate func(begin *httptest.ResponseRecorder) (body []byte, cookies []*http.Cookie)) int {
		begin := e.post("/webauthn/login/begin", nil, false)
		body, cookies := mutate(begin)
		return e.post("/webauthn/login/finish", body, false, cookies...).Code
	}
	// signed by a different key
	if code := try(func(b *httptest.ResponseRecorder) ([]byte, []*http.Cookie) {
		imp := newAuthenticator()
		imp.credID = a.credID
		return imp.assertion(challengeOf(t, b), acct.Handle, 5, origin), b.Result().Cookies()
	}); code != 401 {
		t.Errorf("forged signature: %d", code)
	}
	// wrong origin (phishing site)
	if code := try(func(b *httptest.ResponseRecorder) ([]byte, []*http.Cookie) {
		return a.assertion(challengeOf(t, b), acct.Handle, 6, "https://evil.test"), b.Result().Cookies()
	}); code != 401 {
		t.Errorf("wrong origin: %d", code)
	}
	// no ceremony cookie
	if code := try(func(b *httptest.ResponseRecorder) ([]byte, []*http.Cookie) {
		return a.assertion(challengeOf(t, b), acct.Handle, 7, origin), nil
	}); code != 400 {
		t.Errorf("no ceremony cookie: %d", code)
	}
	// a registration ceremony cannot be replayed as a login
	reg := e.post("/webauthn/register/begin", nil, true)
	if rec := e.post("/webauthn/login/finish", a.assertion(challengeOf(t, reg), acct.Handle, 8, origin), false, reg.Result().Cookies()...); rec.Code != 400 {
		t.Errorf("ceremony purpose confusion: %d", rec.Code)
	}
	// a valid assertion works once; the ceremony cannot be replayed
	begin := e.post("/webauthn/login/begin", nil, false)
	body := a.assertion(challengeOf(t, begin), acct.Handle, 9, origin)
	if rec := e.post("/webauthn/login/finish", body, false, begin.Result().Cookies()...); rec.Code != 200 {
		t.Fatalf("valid login: %d %s", rec.Code, rec.Body)
	}
	// replaying the same assertion with its ceremony cookie is refused because the
	// challenge is spent (it does not rely on the sign counter, which many
	// passkeys leave at 0)
	if rec := e.post("/webauthn/login/finish", body, false, begin.Result().Cookies()...); rec.Code != 400 || !strings.Contains(rec.Body.String(), "PASSKEY_CEREMONY_INVALID") {
		t.Errorf("replayed assertion: %d %s", rec.Code, rec.Body)
	}
	// registering the same credential twice is refused
	b2 := e.post("/webauthn/register/begin", nil, true)
	if rec := e.post("/webauthn/register/finish", a.registration(challengeOf(t, b2)), true, b2.Result().Cookies()...); rec.Code == 201 {
		t.Error("duplicate credential registered")
	}
}

func TestConfigValidation(t *testing.T) {
	good := Config{RPID: rpID, Origins: []string{origin}, StateKey: make([]byte, 32), Store: NewMemoryStore(), Establisher: security.EstablisherFunc(nil)}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Config){
		"short key": func(c *Config) { c.StateKey = nil },
		"no store":  func(c *Config) { c.Store = nil },
		"no origin": func(c *Config) { c.Origins = nil },
		"no rp id":  func(c *Config) { c.RPID = "" },
	} {
		c := good
		mut(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
