package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft/config"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeVault is enough of Vault's HTTP API for the client: logins, token
// lookup and renewal, KV v1 and v2, and a dynamic secret with leases.
type fakeVault struct {
	mu          sync.Mutex
	tokens      map[string]bool
	logins      int
	creds       int
	renewals    int
	renewable   bool // dynamic leases can be renewed
	namespace   string
	kvVersion   map[string]string
	lastVersion string
}

func newFakeVault(t *testing.T) (*fakeVault, *httptest.Server) {
	f := &fakeVault{tokens: map[string]bool{"root-token": true}, renewable: true,
		kvVersion: map[string]string{"1": `{"password":"v1-pass"}`, "2": `{"password":"v2-pass","user":"app"}`}}
	srv := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if f.namespace != "" && r.Header.Get("X-Vault-Namespace") != f.namespace {
		reply(404, map[string]any{"errors": []string{"no handler (namespace)"}})
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if strings.HasSuffix(r.URL.Path, "/login") {
		switch r.URL.Path {
		case "/v1/auth/approle/login":
			if body["role_id"] != "role" || body["secret_id"] != "secret" {
				reply(400, map[string]any{"errors": []string{"invalid role or secret ID"}})
				return
			}
		case "/v1/auth/kubernetes/login", "/v1/auth/jwt/login":
			if body["role"] != "shop" || body["jwt"] != "sa-jwt" {
				reply(403, map[string]any{"errors": []string{"permission denied"}})
				return
			}
		default:
			reply(404, nil)
			return
		}
		f.logins++
		tok := fmt.Sprintf("tok-%d", f.logins)
		f.tokens[tok] = true
		reply(200, map[string]any{"auth": map[string]any{"client_token": tok, "lease_duration": 3600, "renewable": true}})
		return
	}
	if !f.tokens[r.Header.Get("X-Vault-Token")] {
		reply(403, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	switch r.URL.Path {
	case "/v1/auth/token/lookup-self":
		reply(200, map[string]any{"data": map[string]any{"ttl": 0, "renewable": false}})
	case "/v1/auth/token/renew-self":
		reply(200, map[string]any{"auth": map[string]any{"client_token": r.Header.Get("X-Vault-Token"), "lease_duration": 3600, "renewable": true}})
	case "/v1/secret/data/app":
		v := r.URL.Query().Get("version")
		if v == "" {
			v = "2"
		}
		f.lastVersion = v
		data := json.RawMessage(f.kvVersion[v])
		reply(200, map[string]any{"data": map[string]any{"data": data, "metadata": map[string]any{"version": v}}})
	case "/v1/kv1/app":
		reply(200, map[string]any{"lease_duration": 2764800, "data": map[string]any{"token": "kv1-token"}})
	case "/v1/database/creds/shop":
		f.creds++
		reply(200, map[string]any{"lease_id": fmt.Sprintf("database/creds/shop/%d", f.creds), "lease_duration": 60, "renewable": true,
			"data": map[string]any{"username": fmt.Sprintf("v-shop-%d", f.creds), "password": "pw"}})
	case "/v1/sys/leases/renew":
		if !f.renewable {
			reply(400, map[string]any{"errors": []string{"lease is not renewable"}})
			return
		}
		f.renewals++
		reply(200, map[string]any{"lease_id": body["lease_id"], "lease_duration": 60, "renewable": true})
	default:
		reply(404, map[string]any{"errors": []string{}})
	}
}

func source(t *testing.T, srv *httptest.Server, auth AuthConfig, mod ...func(*Config)) *Source {
	t.Helper()
	cfg := Config{Address: srv.URL, Auth: auth}
	for _, m := range mod {
		m(&cfg)
	}
	s, err := New(cfg, quiet, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func field(t *testing.T, v config.SecretValue, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(v.Value), &m); err != nil {
		t.Fatalf("%q: %v", v.Value, err)
	}
	return fmt.Sprint(m[name])
}

func TestKVVersionsAndLogins(t *testing.T) {
	f, srv := newFakeVault(t)
	dir := t.TempDir()
	jwt := filepath.Join(dir, "jwt")
	_ = os.WriteFile(jwt, []byte("sa-jwt\n"), 0o600)
	ctx := context.Background()
	for name, auth := range map[string]AuthConfig{
		"token":      {Method: "token", Token: "root-token"},
		"approle":    {Method: "approle", RoleID: "role", SecretID: "secret"},
		"kubernetes": {Method: "kubernetes", Role: "shop", JWTFile: jwt},
		"jwt":        {Method: "jwt", Role: "shop", JWTFile: jwt},
	} {
		t.Run(name, func(t *testing.T) {
			s := source(t, srv, auth)
			v, err := s.Fetch(ctx, "secret/data/app")
			if err != nil || field(t, v, "password") != "v2-pass" || v.TTL != 0 {
				t.Fatalf("kv2 latest: %v %+v", err, v)
			}
			v, err = s.Fetch(ctx, "secret/data/app?version=1")
			if err != nil || field(t, v, "password") != "v1-pass" || f.lastVersion != "1" {
				t.Fatalf("kv2 pinned version: %v %+v", err, v)
			}
			v, err = s.Fetch(ctx, "kv1/app")
			if err != nil || field(t, v, "token") != "kv1-token" {
				t.Fatalf("kv1: %v %+v", err, v)
			}
		})
	}
	// A missing secret and a refused login are permanent: no point retrying.
	s := source(t, srv, AuthConfig{Method: "token", Token: "root-token"})
	var perm *config.PermanentSecretError
	if _, err := s.Fetch(ctx, "secret/data/nope"); !errors.As(err, &perm) {
		t.Fatalf("not found: %v", err)
	}
	bad := source(t, srv, AuthConfig{Method: "approle", RoleID: "role", SecretID: "wrong"})
	if _, err := bad.Fetch(ctx, "secret/data/app"); !errors.As(err, &perm) || !strings.Contains(err.Error(), "login") {
		t.Fatalf("bad login: %v", err)
	}
	if strings.Contains(fmt.Sprint(bad.Fetch(ctx, "secret/data/app")), "wrong") {
		t.Fatal("an error must not contain the credential")
	}
}

func TestDynamicSecretsRenewThenRotate(t *testing.T) {
	f, srv := newFakeVault(t)
	s := source(t, srv, AuthConfig{Method: "approle", RoleID: "role", SecretID: "secret"})
	ctx := context.Background()
	first, err := s.Fetch(ctx, "database/creds/shop")
	if err != nil || first.TTL != time.Minute || field(t, first, "username") != "v-shop-1" {
		t.Fatalf("%v %+v", err, first)
	}
	// While the lease can be renewed, the same credentials are kept.
	again, err := s.Fetch(ctx, "database/creds/shop")
	if err != nil || again.Value != first.Value || f.renewals != 1 || f.creds != 1 {
		t.Fatalf("renewed: %v %+v renewals %d creds %d", err, again, f.renewals, f.creds)
	}
	// When it cannot be (max TTL reached), new credentials are fetched: the
	// application then rotates to them.
	f.mu.Lock()
	f.renewable = false
	f.mu.Unlock()
	next, err := s.Fetch(ctx, "database/creds/shop")
	if err != nil || field(t, next, "username") != "v-shop-2" {
		t.Fatalf("new credentials: %v %+v", err, next)
	}
}

func TestTokenRevokedMeanwhileLogsInAgain(t *testing.T) {
	f, srv := newFakeVault(t)
	s := source(t, srv, AuthConfig{Method: "approle", RoleID: "role", SecretID: "secret"})
	ctx := context.Background()
	if _, err := s.Fetch(ctx, "secret/data/app"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.tokens = map[string]bool{} // revoked
	f.mu.Unlock()
	if _, err := s.Fetch(ctx, "secret/data/app"); err != nil || f.logins != 2 {
		t.Fatalf("%v after %d logins", err, f.logins)
	}
}

func TestTokenIsRenewedBeforeItExpires(t *testing.T) {
	f, srv := newFakeVault(t)
	s := source(t, srv, AuthConfig{Method: "approle", RoleID: "role", SecretID: "secret"})
	now := time.Now()
	s.now = func() time.Time { return now }
	ctx := context.Background()
	if _, err := s.Fetch(ctx, "secret/data/app"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(41 * time.Minute) // past two thirds of the 1h token
	if _, err := s.Fetch(ctx, "secret/data/app"); err != nil || f.logins != 1 {
		t.Fatalf("renewed, not a new login: %v, %d logins", err, f.logins)
	}
}

func TestNamespaceAndPlainHTTP(t *testing.T) {
	f, srv := newFakeVault(t)
	f.namespace = "team-a"
	s := source(t, srv, AuthConfig{Method: "token", Token: "root-token"}, func(c *Config) { c.Namespace = "team-a" })
	if _, err := s.Fetch(context.Background(), "secret/data/app"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Address: "http://vault:8200", Auth: AuthConfig{Method: "token", Token: "t"}}, quiet, nil); err == nil || !strings.Contains(err.Error(), "clear text") {
		t.Fatalf("plain HTTP must be refused: %v", err)
	}
	if _, err := New(Config{Address: "http://127.0.0.1:8200", AllowInsecureHTTP: true, Auth: AuthConfig{Method: "token", Token: "t"}}, quiet, nil); err != nil {
		t.Fatalf("allowed explicitly: %v", err)
	}
	for _, a := range []AuthConfig{{Method: "token"}, {Method: "approle", RoleID: "r"}, {Method: "kubernetes"}, {Method: "jwt", Role: "r"}, {Method: "ldap"}} {
		if _, err := New(Config{Address: "https://v", Auth: a}, quiet, nil); err == nil {
			t.Errorf("incomplete auth %+v accepted", a)
		}
	}
}
