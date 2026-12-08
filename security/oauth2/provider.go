package oauth2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/security"
)

// Provider describes one identity provider. Set Issuer for an OpenID Connect
// provider (endpoints are discovered and the ID token is verified), or the
// endpoint URLs for a plain OAuth 2.0 provider such as GitHub.
type Provider struct {
	// Name is the URL-safe provider name ("google"); it appears in the login and
	// callback paths and as Principal.Provider.
	Name         string
	ClientID     string
	ClientSecret string
	// ClientSecretFunc, when set, is called for the secret at each code
	// exchange instead of reading ClientSecret, so a rotated secret is picked
	// up without a restart (see ClientConfig.ClientSecretFunc).
	ClientSecretFunc func() string

	// Issuer enables OIDC discovery ({issuer}/.well-known/openid-configuration)
	// and ID-token verification.
	Issuer string
	// AuthURL, TokenURL, UserInfoURL and JWKSURL override or replace discovery.
	AuthURL, TokenURL, UserInfoURL, JWKSURL string

	// Scopes requested. For OIDC "openid" is added when missing.
	Scopes []string
	// AuthParams are extra authorization-request parameters (prompt, hd, ...).
	AuthParams map[string]string
	// AuthStyle is how the client authenticates at the token endpoint: "basic"
	// (the default) or "post".
	AuthStyle string
	// DisablePKCE turns PKCE off for a provider that rejects it. Leave it on.
	DisablePKCE bool
	// Map turns the provider's claims (ID token merged with user info) into a
	// Principal. The default reads the standard OIDC claims.
	Map func(claims map[string]any) (security.Principal, error)
	// AllowInsecure permits http:// endpoints (local development only).
	AllowInsecure bool

	mu       sync.Mutex
	resolved *endpoints
	verifier *security.TokenVerifier
}

type endpoints struct{ auth, token, userinfo, jwks string }

// Google returns the Google OpenID Connect provider.
func Google(clientID, clientSecret string) *Provider {
	return &Provider{Name: "google", ClientID: clientID, ClientSecret: clientSecret, Issuer: "https://accounts.google.com",
		Scopes: []string{"openid", "email", "profile"}}
}

// Microsoft returns the Microsoft identity platform provider for one tenant (a
// tenant ID or domain; the multi-tenant "common" endpoint issues tokens whose
// issuer differs per tenant and is not supported).
func Microsoft(tenant, clientID, clientSecret string) *Provider {
	return &Provider{Name: "microsoft", ClientID: clientID, ClientSecret: clientSecret,
		Issuer: "https://login.microsoftonline.com/" + tenant + "/v2.0", Scopes: []string{"openid", "email", "profile"}}
}

// GitHub returns the GitHub OAuth 2.0 provider (GitHub is not OpenID Connect:
// the identity comes from the user API). The email is taken as given and is
// not marked verified.
func GitHub(clientID, clientSecret string) *Provider {
	return &Provider{Name: "github", ClientID: clientID, ClientSecret: clientSecret,
		AuthURL: "https://github.com/login/oauth/authorize", TokenURL: "https://github.com/login/oauth/access_token",
		UserInfoURL: "https://api.github.com/user", Scopes: []string{"read:user", "user:email"}, AuthStyle: "post",
		Map: func(c map[string]any) (security.Principal, error) {
			id, ok := c["id"].(float64)
			if !ok {
				return security.Principal{}, errors.New("github user has no id")
			}
			p := security.Principal{Subject: fmt.Sprintf("%d", int64(id)), Claims: c}
			p.Email, _ = c["email"].(string)
			p.Name, _ = c["name"].(string)
			if p.Name == "" {
				p.Name, _ = c["login"].(string)
			}
			return p, nil
		}}
}

// OIDC returns a generic OpenID Connect provider found by discovery.
func OIDC(name, issuer, clientID, clientSecret string, scopes ...string) *Provider {
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	return &Provider{Name: name, ClientID: clientID, ClientSecret: clientSecret, Issuer: issuer, Scopes: scopes}
}

func (p *Provider) isOIDC() bool { return p.Issuer != "" }

func (p *Provider) secret() string {
	if p.ClientSecretFunc != nil {
		return p.ClientSecretFunc()
	}
	return p.ClientSecret
}

func (p *Provider) validate() error {
	if p.Name == "" || strings.ContainsAny(p.Name, "/ ?#") {
		return fmt.Errorf("oauth2: provider name %q must be URL-safe", p.Name)
	}
	if p.ClientID == "" {
		return fmt.Errorf("oauth2: provider %q has no client id", p.Name)
	}
	if p.Issuer == "" && (p.AuthURL == "" || p.TokenURL == "") {
		return fmt.Errorf("oauth2: provider %q needs an issuer or auth_url and token_url", p.Name)
	}
	if p.AuthStyle != "" && p.AuthStyle != "basic" && p.AuthStyle != "post" {
		return fmt.Errorf("oauth2: provider %q auth style must be basic or post", p.Name)
	}
	for _, u := range []string{p.Issuer, p.AuthURL, p.TokenURL, p.UserInfoURL, p.JWKSURL} {
		if u != "" && !p.AllowInsecure && !strings.HasPrefix(u, "https://") {
			return fmt.Errorf("oauth2: provider %q url %q must be https://", p.Name, u)
		}
	}
	return nil
}

func (p *Provider) scopes() []string {
	s := append([]string(nil), p.Scopes...)
	if p.isOIDC() {
		for _, x := range s {
			if x == "openid" {
				return s
			}
		}
		s = append([]string{"openid"}, s...)
	}
	return s
}

// resolve fills in endpoints, by discovery when an issuer is set. A failure is
// not cached, so a provider that was down at the first login is retried.
func (p *Provider) resolve(ctx context.Context, client *http.Client) (*endpoints, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.resolved != nil {
		return p.resolved, nil
	}
	e := &endpoints{auth: p.AuthURL, token: p.TokenURL, userinfo: p.UserInfoURL, jwks: p.JWKSURL}
	if p.Issuer != "" {
		doc, err := discover(ctx, client, p.Issuer)
		if err != nil {
			return nil, err
		}
		if doc.Issuer != p.Issuer {
			return nil, fmt.Errorf("oauth2: discovery issuer %q does not match configured %q", doc.Issuer, p.Issuer)
		}
		fill := func(dst *string, v string) {
			if *dst == "" {
				*dst = v
			}
		}
		fill(&e.auth, doc.AuthorizationEndpoint)
		fill(&e.token, doc.TokenEndpoint)
		fill(&e.userinfo, doc.UserinfoEndpoint)
		fill(&e.jwks, doc.JWKSURI)
	}
	if e.auth == "" || e.token == "" {
		return nil, fmt.Errorf("oauth2: provider %q has no authorization or token endpoint", p.Name)
	}
	for _, u := range []string{e.auth, e.token, e.userinfo, e.jwks} {
		if u != "" && !p.AllowInsecure && !strings.HasPrefix(u, "https://") {
			return nil, fmt.Errorf("oauth2: provider %q endpoint %q must be https://", p.Name, u)
		}
	}
	if p.isOIDC() {
		if e.jwks == "" {
			return nil, fmt.Errorf("oauth2: provider %q publishes no jwks_uri", p.Name)
		}
		v, err := security.NewTokenVerifier(security.JWTConfig{JWKSURL: e.jwks, Issuer: p.Issuer, Audience: []string{p.ClientID},
			RequireExpiry: true, AllowInsecureJWKS: p.AllowInsecure}, client)
		if err != nil {
			return nil, err
		}
		p.verifier = v
	}
	p.resolved = e
	return e, nil
}

type discoveryDoc struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

func discover(ctx context.Context, client *http.Client, issuer string) (*discoveryDoc, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oauth2: OIDC discovery: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oauth2: OIDC discovery returned %s", res.Status)
	}
	var d discoveryDoc
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&d); err != nil {
		return nil, fmt.Errorf("oauth2: OIDC discovery: %w", err)
	}
	return &d, nil
}

func defaultMap(c map[string]any) (security.Principal, error) {
	sub, _ := c["sub"].(string)
	if sub == "" {
		return security.Principal{}, errors.New("the provider returned no subject")
	}
	p := security.Principal{Subject: sub, Claims: c}
	p.Email, _ = c["email"].(string)
	p.EmailVerified, _ = c["email_verified"].(bool)
	p.Name, _ = c["name"].(string)
	return p, nil
}
