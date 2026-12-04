package azure

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azsecrets"
	"github.com/Octophyn/graft/config"
)

// fakeCredential hands out a fixed token (the fake vault checks for it).
type fakeCredential struct{ calls atomic.Int32 }

func (c *fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.calls.Add(1)
	return azcore.AccessToken{Token: "test-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

// fakeVault is Key Vault's GetSecret, behind its challenge handshake: a
// request without a token gets a 401 naming the token's audience.
func fakeVault(t *testing.T) *httptest.Server {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tenant", resource="https://vault.azure.net"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // secrets/<name>[/<version>]
		fail := func(status int, code string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": code}})
		}
		if len(parts) < 2 || parts[0] != "secrets" {
			fail(400, "BadParameter")
			return
		}
		version := ""
		if len(parts) == 3 {
			version = parts[2]
		}
		enabled := true
		var value string
		switch {
		case parts[1] == "db" && version == "":
			value = `{"dsn":"postgres://db/shop"}`
		case parts[1] == "db" && version == "v1":
			value = `{"dsn":"postgres://old"}`
		case parts[1] == "off":
			value, enabled = "x", false
		case parts[1] == "denied":
			fail(403, "Forbidden")
			return
		case parts[1] == "busy":
			fail(503, "ServiceUnavailable")
			return
		default:
			fail(404, "SecretNotFound")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"value": value, "id": "https://" + r.Host + "/secrets/" + parts[1] + "/v",
			"attributes": map[string]any{"enabled": enabled}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFetch(t *testing.T) {
	srv := fakeVault(t)
	cred := &fakeCredential{}
	opts := &azsecrets.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: srv.Client(),
		Retry: policy.RetryOptions{MaxRetries: -1}}, DisableChallengeResourceVerification: true}
	s, err := New(Config{}, cred, opts)
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	ctx := context.Background()
	v, err := s.Fetch(ctx, host+"/db")
	if err != nil || v.Value != `{"dsn":"postgres://db/shop"}` || cred.calls.Load() == 0 {
		t.Fatalf("%v %+v (token requests %d)", err, v, cred.calls.Load())
	}
	if v, err := s.Fetch(ctx, host+"/db?version=v1"); err != nil || !strings.Contains(v.Value, "old") {
		t.Fatalf("pinned version: %v %+v", err, v)
	}
	var perm *config.PermanentSecretError
	for _, ref := range []string{host + "/missing", host + "/denied", host + "/off", "novault", host + "/a/b", host + "/db?ver=1"} {
		if _, err := s.Fetch(ctx, ref); !errors.As(err, &perm) {
			t.Errorf("%q: want a permanent error, got %v", ref, err)
		}
	}
	if _, err := s.Fetch(ctx, host+"/busy"); err == nil || errors.As(err, &perm) {
		t.Errorf("unavailable is worth retrying: %v", err)
	}
}

func TestVaultNamesBecomeHosts(t *testing.T) {
	s, _ := New(Config{DNSSuffix: "vault.azure.cn"}, &fakeCredential{}, nil)
	if _, err := s.client("shop"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.clients["https://shop.vault.azure.cn"]; !ok {
		t.Fatalf("%v", s.clients)
	}
	if _, err := s.client("shop.vault.azure.net"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.clients["https://shop.vault.azure.net"]; !ok {
		t.Fatalf("a full host name is used as it is: %v", s.clients)
	}
}
