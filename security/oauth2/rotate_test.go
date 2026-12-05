package oauth2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// ClientSecretFunc is asked at every token request, so a rotated secret is
// used without rebuilding the source.
func TestClientSecretFuncFollowsRotation(t *testing.T) {
	var seen atomic.Value
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pw, _ := r.BasicAuth()
		seen.Store(pw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":1}`))
	}))
	defer idp.Close()
	var secret atomic.Value
	secret.Store("first-secret")
	src, err := ClientCredentials(ClientConfig{TokenURL: idp.URL, ClientID: "cid", ClientSecret: "ignored",
		ClientSecretFunc: func() string { return secret.Load().(string) }, AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := src.Token(ctx); err != nil || seen.Load() != "first-secret" {
		t.Fatalf("%v %v", err, seen.Load())
	}
	secret.Store("second-secret")
	if _, err := src.Token(ctx); err != nil || seen.Load() != "second-secret" {
		t.Fatalf("after rotation: %v %v", err, seen.Load())
	}
	p := &Provider{ClientSecret: "static"}
	if p.secret() != "static" {
		t.Fatal(p.secret())
	}
	p.ClientSecretFunc = func() string { return "live" }
	if p.secret() != "live" {
		t.Fatal(p.secret())
	}
}
