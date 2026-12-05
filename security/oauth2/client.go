package oauth2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// TokenSource supplies a current access token, fetching or refreshing it when
// needed. Implementations are safe for concurrent use.
type TokenSource interface {
	Token(ctx context.Context) (Token, error)
}

// TokenSourceFunc adapts a function to a TokenSource, for tokens obtained some
// other way (a vault, a metadata server).
type TokenSourceFunc func(ctx context.Context) (Token, error)

// Token implements TokenSource.
func (f TokenSourceFunc) Token(ctx context.Context) (Token, error) { return f(ctx) }

// ClientConfig configures the client sources.
type ClientConfig struct {
	TokenURL     string
	ClientID     string
	ClientSecret string
	// ClientSecretFunc, when set, is called for the secret at each token
	// request instead of reading ClientSecret, so a rotated secret is picked
	// up without a restart. With configuration, read it from a
	// config.Dynamic, which follows secret rotation:
	//
	//	creds, _ := config.NewDynamic[PartnerAPI](cfg, "partner")
	//	oauth2.ClientConfig{..., ClientSecretFunc: func() string { return creds.Get().ClientSecret }}
	ClientSecretFunc func() string
	// Scopes requested by the client-credentials grant.
	Scopes []string
	// Params are extra form fields (audience, resource).
	Params url.Values
	// AuthStyle is "basic" (default) or "post".
	AuthStyle string
	// Skew renews a token this long before it expires (default 30s).
	Skew time.Duration
	// Client is the HTTP client (default: 15s timeout).
	Client *http.Client
	// AllowInsecure permits an http:// token URL (local development only).
	AllowInsecure bool
}

func (c *ClientConfig) secret() string {
	if c.ClientSecretFunc != nil {
		return c.ClientSecretFunc()
	}
	return c.ClientSecret
}

func (c *ClientConfig) check() error {
	if c.TokenURL == "" || c.ClientID == "" {
		return errors.New("oauth2: a token url and client id are required")
	}
	if !c.AllowInsecure && !strings.HasPrefix(c.TokenURL, "https://") {
		return errors.New("oauth2: token url must be https:// (AllowInsecure is for local development)")
	}
	if c.AuthStyle != "" && c.AuthStyle != "basic" && c.AuthStyle != "post" {
		return errors.New("oauth2: auth style must be basic or post")
	}
	if c.Skew <= 0 {
		c.Skew = 30 * time.Second
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 15 * time.Second}
	}
	return nil
}

// cachedSource caches the token and serialises refreshes, so concurrent callers
// share one request to the token endpoint.
type cachedSource struct {
	mu    sync.Mutex
	skew  time.Duration
	tok   Token
	fetch func(ctx context.Context, current Token) (Token, error)
}

func (s *cachedSource) Token(ctx context.Context) (Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok.Valid(s.skew) {
		return s.tok, nil
	}
	t, err := s.fetch(ctx, s.tok)
	if err != nil {
		return Token{}, err
	}
	s.tok = t
	return t, nil
}

// ClientCredentials returns a source for the client-credentials grant
// (service-to-service calls), caching the token until shortly before it expires.
func ClientCredentials(c ClientConfig) (TokenSource, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	return &cachedSource{skew: c.Skew, fetch: func(ctx context.Context, _ Token) (Token, error) {
		form := url.Values{"grant_type": {"client_credentials"}}
		if len(c.Scopes) > 0 {
			form.Set("scope", strings.Join(c.Scopes, " "))
		}
		for k, v := range c.Params {
			form[k] = v
		}
		return requestToken(ctx, c.Client, c.TokenURL, c.ClientID, c.secret(), c.AuthStyle, form)
	}}, nil
}

// RefreshToken returns a source that renews an access token from a refresh
// token, following refresh-token rotation (a new refresh token in the response
// replaces the old one). start may carry a still-valid access token.
func RefreshToken(c ClientConfig, start Token) (TokenSource, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	if start.RefreshToken == "" && !start.Valid(c.Skew) {
		return nil, errors.New("oauth2: a refresh token is required")
	}
	return &cachedSource{skew: c.Skew, tok: start, fetch: func(ctx context.Context, cur Token) (Token, error) {
		if cur.RefreshToken == "" {
			return Token{}, errors.New("oauth2: the token expired and there is no refresh token")
		}
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {cur.RefreshToken}}
		if len(c.Scopes) > 0 {
			form.Set("scope", strings.Join(c.Scopes, " "))
		}
		t, err := requestToken(ctx, c.Client, c.TokenURL, c.ClientID, c.secret(), c.AuthStyle, form)
		if err != nil {
			return Token{}, err
		}
		if t.RefreshToken == "" {
			t.RefreshToken = cur.RefreshToken
		}
		return t, nil
	}}, nil
}

type bearerTransport struct {
	src  TokenSource
	base http.RoundTripper
}

// Transport returns a RoundTripper that sends "Authorization: Bearer <token>"
// from src on every request, replacing any Authorization header. A nil base
// means http.DefaultTransport. Use it as the Transport of an http.Client (or
// hand it to the httpclient module) to call an API that needs OAuth 2.0.
func Transport(src TokenSource, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &bearerTransport{src, base}
}

func (t *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := t.src.Token(r.Context())
	if err != nil {
		return nil, fmt.Errorf("oauth2: obtaining an access token: %w", err)
	}
	r2 := r.Clone(r.Context()) // a RoundTripper must not modify the caller's request
	typ := tok.TokenType
	if typ == "" || strings.EqualFold(typ, "bearer") {
		typ = "Bearer"
	}
	r2.Header.Set("Authorization", typ+" "+tok.AccessToken)
	return t.base.RoundTrip(r2)
}
