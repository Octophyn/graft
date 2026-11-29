package oauth2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Token is an OAuth 2.0 token response.
type Token struct {
	AccessToken  string
	TokenType    string
	RefreshToken string
	IDToken      string
	// Expiry is zero when the provider gave no lifetime.
	Expiry time.Time
}

// Valid reports whether the access token is present and not about to expire
// (within skew).
func (t Token) Valid(skew time.Duration) bool {
	return t.AccessToken != "" && (t.Expiry.IsZero() || time.Until(t.Expiry) > skew)
}

// requestToken posts form to the token endpoint, authenticating the client.
func requestToken(ctx context.Context, client *http.Client, tokenURL, id, secret, style string, form url.Values) (Token, error) {
	if style == "post" {
		form.Set("client_id", id)
		if secret != "" {
			form.Set("client_secret", secret)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if style != "post" {
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	res, err := client.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("oauth2: token request: %w", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return Token{}, fmt.Errorf("oauth2: token response: %w", err)
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		ExpiresIn    any    `json:"expires_in"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return Token{}, fmt.Errorf("oauth2: token endpoint answered %d with a body that is not JSON", res.StatusCode)
	}
	if out.Error != "" {
		return Token{}, fmt.Errorf("oauth2: token endpoint refused: %s %s", out.Error, out.Description)
	}
	if res.StatusCode != http.StatusOK || out.AccessToken == "" {
		return Token{}, fmt.Errorf("oauth2: token endpoint answered %d without an access token", res.StatusCode)
	}
	t := Token{AccessToken: out.AccessToken, TokenType: out.TokenType, RefreshToken: out.RefreshToken, IDToken: out.IDToken}
	switch v := out.ExpiresIn.(type) {
	case float64:
		t.Expiry = time.Now().Add(time.Duration(v) * time.Second)
	case string:
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			t.Expiry = time.Now().Add(time.Duration(n) * time.Second)
		}
	}
	return t, nil
}
