// Package vault resolves ${vault://...} secret references against HashiCorp
// Vault, over its HTTP API (no Vault SDK).
//
//	graft.Run(graft.Name("shop"), vault.Module(), db.Module(), ...)
//
//	database:
//	  dsn: postgres://${vault://database/creds/shop#username}:${vault://database/creds/shop#password}@db/shop
//	security:
//	  jwt:
//	    secret: ${vault://secret/data/shop/jwt#value}
//
// A reference is the API path of the secret (for KV version 2 that includes
// "data/": secret/data/shop/jwt), optionally ?version=N, then #field to pick
// one value. KV v1 and v2 secrets are read; dynamic secrets (database/creds/...,
// anything with a lease) are renewed while Vault allows it, and new credentials
// are fetched when a lease cannot be extended, which the application then
// rotates to (a database opens new connections with them).
package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/internal/tlsfiles"
)

// Source fetches secrets from Vault. It implements config.SecretSource.
type Source struct {
	cfg  Config
	log  *slog.Logger
	hc   *http.Client
	base *url.URL
	now  func() time.Time

	mu        sync.Mutex
	token     string
	obtained  time.Time
	ttl       time.Duration // 0: the token does not expire
	renewable bool

	leases map[string]*lease // by reference
}

type lease struct {
	id    string
	value string
	ttl   time.Duration
}

// New checks the configuration and prepares the client; the first login
// happens with the first fetch.
func New(cfg Config, log *slog.Logger, hc *http.Client) (*Source, error) {
	if log == nil {
		log = slog.Default()
	}
	u, err := url.Parse(strings.TrimRight(cfg.Address, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("vault: address %q is not an http(s) URL", cfg.Address)
	}
	if u.Scheme == "http" && !cfg.AllowInsecureHTTP {
		return nil, fmt.Errorf("vault: %s is plain HTTP, which sends secrets and tokens in clear text; use https, or set allow_insecure_http for a local development server", cfg.Address)
	}
	if hc == nil {
		tlsCfg, err := tlsfiles.Client(tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName})
		if err != nil {
			return nil, fmt.Errorf("vault: %w", err)
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = tlsCfg
		hc = &http.Client{Transport: tr, Timeout: 30 * time.Second}
	}
	a := cfg.Auth
	switch a.Method {
	case "", "token":
		if a.Token == "" && a.TokenFile == "" {
			return nil, errors.New("vault: auth method token needs auth.token or auth.token_file")
		}
	case "approle":
		if a.RoleID == "" || (a.SecretID == "" && a.SecretIDFile == "") {
			return nil, errors.New("vault: auth method approle needs auth.role_id and auth.secret_id or auth.secret_id_file")
		}
	case "kubernetes", "jwt":
		if a.Role == "" {
			return nil, fmt.Errorf("vault: auth method %s needs auth.role", a.Method)
		}
		if a.Method == "jwt" && a.JWTFile == "" {
			return nil, errors.New("vault: auth method jwt needs auth.jwt_file")
		}
	default:
		return nil, fmt.Errorf("vault: unknown auth method %q", a.Method)
	}
	return &Source{cfg: cfg, log: log, hc: hc, base: u, now: time.Now, leases: map[string]*lease{}}, nil
}

// Fetch implements config.SecretSource.
func (s *Source) Fetch(ctx context.Context, ref string) (config.SecretValue, error) {
	path, query, _ := strings.Cut(ref, "?")
	path = strings.Trim(path, "/")
	if path == "" {
		return config.SecretValue{}, &config.PermanentSecretError{Err: errors.New("vault: empty secret path")}
	}
	// A lease still renewable is extended instead of creating new credentials.
	s.mu.Lock()
	l := s.leases[ref]
	s.mu.Unlock()
	if l != nil {
		if ttl, err := s.renewLease(ctx, l); err == nil && ttl >= 10*time.Second {
			return config.SecretValue{Value: l.value, TTL: ttl}, nil
		}
		s.mu.Lock()
		delete(s.leases, ref)
		s.mu.Unlock()
	}
	var resp struct {
		LeaseID       string          `json:"lease_id"`
		LeaseDuration int64           `json:"lease_duration"`
		Renewable     bool            `json:"renewable"`
		Data          json.RawMessage `json:"data"`
	}
	target := "/v1/" + path
	if query != "" {
		target += "?" + query
	}
	if err := s.call(ctx, http.MethodGet, target, nil, &resp); err != nil {
		return config.SecretValue{}, err
	}
	value, err := secretData(resp.Data)
	if err != nil {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("vault: %s: %w", path, err)}
	}
	v := config.SecretValue{Value: value}
	if resp.LeaseID != "" && resp.LeaseDuration > 0 {
		v.TTL = time.Duration(resp.LeaseDuration) * time.Second
		if resp.Renewable {
			s.mu.Lock()
			s.leases[ref] = &lease{id: resp.LeaseID, value: value, ttl: v.TTL}
			s.mu.Unlock()
		}
	}
	return v, nil
}

// secretData is the secret as a JSON object: data.data for KV version 2
// (which nests the values next to their metadata), data otherwise.
func secretData(raw json.RawMessage) (string, error) {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outer); err != nil || outer == nil {
		return "", errors.New("the response holds no data")
	}
	inner, hasData := outer["data"]
	_, hasMeta := outer["metadata"]
	if hasData && hasMeta && len(outer) == 2 {
		if string(inner) == "null" {
			return "", errors.New("this version of the secret was deleted")
		}
		return string(inner), nil
	}
	return string(raw), nil
}

func (s *Source) renewLease(ctx context.Context, l *lease) (time.Duration, error) {
	var resp struct {
		LeaseDuration int64 `json:"lease_duration"`
	}
	body := map[string]any{"lease_id": l.id, "increment": int64(l.ttl / time.Second)}
	if err := s.call(ctx, http.MethodPut, "/v1/sys/leases/renew", body, &resp); err != nil {
		return 0, err
	}
	return time.Duration(resp.LeaseDuration) * time.Second, nil
}

// call sends one request with a valid token. A 403 (a token revoked
// meanwhile) is retried once after logging in again.
func (s *Source) call(ctx context.Context, method, path string, body, out any) error {
	for attempt := 0; ; attempt++ {
		token, err := s.ensureToken(ctx)
		if err != nil {
			return err
		}
		status, err := s.do(ctx, method, path, token, body, out)
		if status == http.StatusForbidden && attempt == 0 && s.cfg.Auth.Method != "token" {
			s.mu.Lock()
			s.token = ""
			s.mu.Unlock()
			continue
		}
		return err
	}
}

// do sends one request. Errors that retrying cannot fix (not found, denied,
// a bad request) are config.PermanentSecretError.
func (s *Source) do(ctx context.Context, method, path, token string, body, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base.String()+path, rd)
	if err != nil {
		return 0, err
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if s.cfg.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", s.cfg.Namespace)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("vault: %s %s: %w", method, redactPath(path), err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return res.StatusCode, fmt.Errorf("vault: reading the response: %w", err)
	}
	if res.StatusCode >= 300 {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(data, &e)
		msg := fmt.Errorf("vault: %s %s: %s %s", method, redactPath(path), res.Status, strings.Join(e.Errors, "; "))
		switch res.StatusCode {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
			return res.StatusCode, &config.PermanentSecretError{Err: msg}
		}
		return res.StatusCode, msg
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return res.StatusCode, fmt.Errorf("vault: %s %s: unreadable response: %w", method, redactPath(path), err)
		}
	}
	return res.StatusCode, nil
}

// redactPath keeps the query (a version) out of errors and logs; the path
// itself names the secret, not its value.
func redactPath(p string) string { path, _, _ := strings.Cut(p, "?"); return path }

// ensureToken returns a token valid for a while, logging in or renewing it
// once two thirds of its life have passed.
func (s *Source) ensureToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	token, obtained, ttl, renewable := s.token, s.obtained, s.ttl, s.renewable
	s.mu.Unlock()
	if token != "" && (ttl == 0 || s.now().Before(obtained.Add(ttl*2/3))) {
		return token, nil
	}
	if token != "" && renewable {
		var resp authResponse
		if _, err := s.do(ctx, http.MethodPost, "/v1/auth/token/renew-self", token, map[string]any{}, &resp); err == nil && resp.Auth.ClientToken != "" {
			s.setToken(resp.Auth.ClientToken, resp.Auth.LeaseDuration, resp.Auth.Renewable)
			return resp.Auth.ClientToken, nil
		}
		s.log.Warn("vault: renewing the token failed; logging in again")
	}
	return s.login(ctx)
}

type authResponse struct {
	Auth struct {
		ClientToken   string `json:"client_token"`
		LeaseDuration int64  `json:"lease_duration"`
		Renewable     bool   `json:"renewable"`
	} `json:"auth"`
}

func (s *Source) setToken(token string, leaseSeconds int64, renewable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token, s.obtained, s.ttl, s.renewable = token, s.now(), time.Duration(leaseSeconds)*time.Second, renewable
}

func (s *Source) login(ctx context.Context) (string, error) {
	a := s.cfg.Auth
	mount := a.Mount
	if mount == "" {
		mount = a.Method
	}
	mount = strings.Trim(mount, "/")
	var body map[string]any
	switch a.Method {
	case "", "token":
		token := a.Token
		if a.TokenFile != "" {
			b, err := readCredential(a.TokenFile)
			if err != nil {
				return "", err
			}
			token = b
		}
		// Learn how long the token lives, so it is renewed in time.
		var resp struct {
			Data struct {
				TTL       int64 `json:"ttl"`
				Renewable bool  `json:"renewable"`
			} `json:"data"`
		}
		if _, err := s.do(ctx, http.MethodGet, "/v1/auth/token/lookup-self", token, nil, &resp); err != nil {
			return "", fmt.Errorf("vault: the token was refused: %w", err)
		}
		s.setToken(token, resp.Data.TTL, resp.Data.Renewable)
		return token, nil
	case "approle":
		secretID := a.SecretID
		if a.SecretIDFile != "" {
			b, err := readCredential(a.SecretIDFile)
			if err != nil {
				return "", err
			}
			secretID = b
		}
		body = map[string]any{"role_id": a.RoleID, "secret_id": secretID}
	case "kubernetes", "jwt":
		file := a.JWTFile
		if file == "" {
			file = serviceAccountToken
		}
		jwt, err := readCredential(file)
		if err != nil {
			return "", err
		}
		body = map[string]any{"role": a.Role, "jwt": jwt}
	}
	var resp authResponse
	if _, err := s.do(ctx, http.MethodPost, "/v1/auth/"+mount+"/login", "", body, &resp); err != nil {
		return "", fmt.Errorf("vault: login (%s) failed: %w", a.Method, err)
	}
	if resp.Auth.ClientToken == "" {
		return "", fmt.Errorf("vault: login (%s) returned no token", a.Method)
	}
	s.setToken(resp.Auth.ClientToken, resp.Auth.LeaseDuration, resp.Auth.Renewable)
	return resp.Auth.ClientToken, nil
}

func readCredential(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", &config.PermanentSecretError{Err: fmt.Errorf("vault: reading %s: %w", path, err)}
	}
	return strings.TrimSpace(string(b)), nil
}
