package integration

// The security module against a real identity provider: Keycloak, with the
// realm in scripts/keycloak-realm.json (client graft-it obtains tokens with
// client credentials, graft-api is the resource server that introspects them).

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/web"
)

const (
	kcClient, kcClientSecret = "graft-it", "graft-it-secret"
	kcAPI, kcAPISecret       = "graft-api", "graft-api-secret"
)

// kcToken gets an access token for graft-it by client credentials.
func kcToken(t *testing.T, issuer string, scope ...string) string {
	t.Helper()
	form := url.Values{"grant_type": {"client_credentials"}}
	if len(scope) > 0 {
		form.Set("scope", strings.Join(scope, " "))
	}
	req, _ := http.NewRequest("POST", issuer+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(kcClient, kcClientSecret)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || body.AccessToken == "" {
		t.Fatalf("token request: %d %v", res.StatusCode, err)
	}
	return body.AccessToken
}

func bearer(tok string) *http.Request {
	r := httptest.NewRequest("GET", "/x", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	return r
}

func tamper(tok string) string {
	i := strings.LastIndexByte(tok, '.') + 5
	c := byte('A')
	if tok[i] == 'A' {
		c = 'B'
	}
	return tok[:i] + string(c) + tok[i+1:]
}

func TestKeycloakTokenVerifier(t *testing.T) {
	issuer := need(t, "GRAFT_IT_KEYCLOAK_ISSUER")
	cfg := security.JWTConfig{JWKSURL: issuer + "/protocol/openid-connect/certs", Issuer: issuer, Audience: []string{kcAPI},
		AllowInsecureJWKS: true, RequireExpiry: true, Leeway: 30 * time.Second}
	v, err := security.NewTokenVerifier(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok := kcToken(t, issuer)
	claims, err := v.Verify(context.Background(), tok)
	if err != nil {
		t.Fatalf("a Keycloak token must verify against its JWKS: %v", err)
	}
	if claims["azp"] != kcClient || claims["iss"] != issuer {
		t.Fatalf("claims: %v", claims)
	}
	if _, err := v.Verify(context.Background(), tamper(tok)); err == nil {
		t.Fatal("a token with a changed signature must be refused")
	}
	cfg.Audience = []string{"some-other-api"}
	other, _ := security.NewTokenVerifier(cfg, nil)
	if _, err := other.Verify(context.Background(), tok); err == nil {
		t.Fatal("a token issued for another audience must be refused")
	}
	cfg.Audience, cfg.Issuer = []string{kcAPI}, issuer+"-not"
	wrongIss, _ := security.NewTokenVerifier(cfg, nil)
	if _, err := wrongIss.Verify(context.Background(), tok); err == nil {
		t.Fatal("a token from another issuer must be refused")
	}
}

// The whole module with oidc.issuer: discovery, JWKS, audience and the scope
// check on real endpoints.
func TestKeycloakOIDCThroughTheModule(t *testing.T) {
	issuer := need(t, "GRAFT_IT_KEYCLOAK_ISSUER")
	r := web.NewRouter()
	ok := func(context.Context, web.Empty) (map[string]string, error) {
		return map[string]string{"ok": "yes"}, nil
	}
	web.Get(r, "/orders", web.Endpoint[web.Empty, map[string]string]{Name: "orders", Auth: web.Scopes("orders"), Run: ok})
	web.Get(r, "/reports", web.Endpoint[web.Empty, map[string]string]{Name: "reports", Auth: web.Scopes("reports"), Run: ok})
	cfg := security.Config{DefaultAccess: "authenticated", OIDC: security.OIDCConfig{Issuer: issuer},
		JWT: security.JWTConfig{Audience: []string{kcAPI}, AllowInsecureJWKS: true, RequireExpiry: true, Leeway: 30 * time.Second,
			RolesClaim: "roles", ScopesClaim: "scope"}}
	sec, err := security.New(cfg, slog.New(slog.DiscardHandler), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := sec.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	call := func(path, tok string) int {
		req := httptest.NewRequest("GET", path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	tok := kcToken(t, issuer)
	if code := call("/orders", tok); code != 200 {
		t.Fatalf("the default scope: %d", code)
	}
	if code := call("/reports", tok); code != 403 {
		t.Fatalf("a scope the token does not carry: %d", code)
	}
	if code := call("/reports", kcToken(t, issuer, "reports")); code != 200 {
		t.Fatalf("a token that asked for the optional scope: %d", code)
	}
	if code := call("/orders", tamper(tok)); code != 401 {
		t.Fatalf("a tampered token: %d", code)
	}
	if code := call("/orders", ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
}

func TestKeycloakIntrospection(t *testing.T) {
	issuer := need(t, "GRAFT_IT_KEYCLOAK_ISSUER")
	cfg := security.IntrospectionConfig{URL: issuer + "/protocol/openid-connect/token/introspect", ClientID: kcAPI, ClientSecret: kcAPISecret,
		Issuer: issuer, Audience: kcAPI, CacheTTL: -1, AllowInsecure: true}
	a, err := security.Introspection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tok := kcToken(t, issuer)
	id, ok, err := a.Authenticate(bearer(tok))
	if err != nil || !ok || id.Subject == "" || !id.HasScope("orders") {
		t.Fatalf("an active token: %+v ok=%v err=%v", id, ok, err)
	}
	if _, ok, err := a.Authenticate(bearer("not-a-token")); !ok || err == nil || isUnavailable(err) {
		t.Fatalf("an unknown token is invalid, not an outage: ok=%v err=%v", ok, err)
	}

	// Revoked at the provider: introspection must say inactive.
	form := url.Values{"token": {tok}, "token_type_hint": {"access_token"}}
	req, _ := http.NewRequest("POST", issuer+"/protocol/openid-connect/revoke", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(kcClient, kcClientSecret)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	if _, ok, err := a.Authenticate(bearer(tok)); !ok || err == nil || isUnavailable(err) {
		t.Fatalf("a revoked token must be refused: ok=%v err=%v", ok, err)
	}

	// This service's own credentials are wrong: that is an outage of the
	// check (503), not a bad token (401).
	cfg.ClientSecret = "wrong"
	bad, _ := security.Introspection(cfg)
	if _, ok, err := bad.Authenticate(bearer(kcToken(t, issuer))); !ok || !isUnavailable(err) {
		t.Fatalf("a refused introspection call must be unavailable: ok=%v err=%v", ok, err)
	}
}

// isUnavailable reports whether err came from security.Unavailable (the guard
// answers those with 503; its message is the stable way to tell from outside).
func isUnavailable(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "authentication unavailable:")
}
