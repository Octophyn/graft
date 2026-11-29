package security

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// RememberConfig is the "security.remember_me" configuration section.
//
//	security:
//	  remember_me:
//	    enabled: true
//	    lifetime: 720h
type RememberConfig struct {
	// Enabled turns remember-me on (used by the module; RememberMe itself does
	// not read it).
	Enabled bool
	// CookieName is the cookie. The "__Host-" prefix needs Secure; use another
	// name for local HTTP.
	CookieName string `config:"cookie_name" default:"__Host-graft_remember"`
	// Secure sets the cookie's Secure flag.
	Secure bool `default:"true"`
	// Lifetime is how long a remembered login lasts without being renewed; each
	// rotation extends it.
	Lifetime time.Duration `default:"720h" validate:"min=1m"`
	// RotateAfter replaces the token on a use when it is older than this, so a
	// stolen cookie is only useful until the real user returns.
	RotateAfter time.Duration `config:"rotate_after" default:"1h" validate:"min=1s"`
	// Grace keeps the previous token valid this long after a rotation, so two
	// parallel requests carrying the old cookie are not mistaken for theft.
	Grace time.Duration `default:"30s" validate:"min=0s"`
	// TrustedOrigins may send unsafe requests authenticated by this cookie, in
	// addition to the service's own origin. Unsafe requests (POST, PUT, ...)
	// without a matching Origin header are refused: remember-me has no CSRF
	// token, so it relies on SameSite=Strict and this check.
	TrustedOrigins []string `config:"trusted_origins"`
}

// RememberToken is the server-side record of one remembered login. The cookie
// holds a series identifier and a secret; the store keeps only their digests.
type RememberToken struct {
	Subject string
	// Hash is the digest of the current secret; PrevHash the one before the
	// last rotation (valid until Rotated+Grace).
	Hash     string
	PrevHash string
	Created  time.Time
	Rotated  time.Time
	Expires  time.Time
}

// RememberStore keeps remembered logins, keyed by the digest of a series
// identifier. Implementations must be safe for concurrent use, and may drop
// entries past Expires. security/storetest checks an implementation.
type RememberStore interface {
	// Load returns the token of series; ok is false when there is none.
	Load(ctx context.Context, series string) (t RememberToken, ok bool, err error)
	// Save stores a new series.
	Save(ctx context.Context, series string, t RememberToken) error
	// Rotate replaces the token of series with t only if its current Hash is
	// still fromHash, atomically (a compare-and-swap: a conditional UPDATE, a
	// Redis WATCH or Lua script). ok is false when another request rotated it
	// first or the series is gone; t is then not written. Two requests that
	// rotate the same cookie at once must not both succeed, or the browser
	// keeps one secret while the store holds the other and the next request
	// looks like theft.
	Rotate(ctx context.Context, series, fromHash string, t RememberToken) (ok bool, err error)
	Delete(ctx context.Context, series string) error
	// DeleteSubject removes every remembered login of subject.
	DeleteSubject(ctx context.Context, subject string) error
}

// MemoryRememberStore is an in-process RememberStore for development and a
// single instance.
type MemoryRememberStore struct {
	mu sync.Mutex
	m  map[string]RememberToken
}

// NewMemoryRememberStore returns an empty store.
func NewMemoryRememberStore() *MemoryRememberStore {
	return &MemoryRememberStore{m: map[string]RememberToken{}}
}

// Load implements RememberStore.
func (s *MemoryRememberStore) Load(_ context.Context, series string) (RememberToken, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[series]
	return t, ok, nil
}

// Save implements RememberStore.
func (s *MemoryRememberStore) Save(_ context.Context, series string, t RememberToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.m)%1024 == 1023 {
		now := time.Now()
		for k, v := range s.m {
			if !v.Expires.After(now) {
				delete(s.m, k)
			}
		}
	}
	s.m[series] = t
	return nil
}

// Rotate implements RememberStore.
func (s *MemoryRememberStore) Rotate(_ context.Context, series, fromHash string, t RememberToken) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.m[series]
	if !ok || cur.Hash != fromHash {
		return false, nil
	}
	s.m[series] = t
	return true, nil
}

// Delete implements RememberStore.
func (s *MemoryRememberStore) Delete(_ context.Context, series string) error {
	s.mu.Lock()
	delete(s.m, series)
	s.mu.Unlock()
	return nil
}

// DeleteSubject implements RememberStore.
func (s *MemoryRememberStore) DeleteSubject(_ context.Context, subject string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m {
		if v.Subject == subject {
			delete(s.m, k)
		}
	}
	return nil
}

// RememberMe issues and honours long-lived "remember me" cookies using the
// rotating persistent-token scheme: a series identifier stays fixed while the
// secret changes. A stale secret presented after the grace period means the
// cookie was copied, and every remembered login of that user is revoked.
type RememberMe struct {
	cfg   RememberConfig
	store RememberStore
	load  func(ctx context.Context, subject string) (graft.Identity, error)
	log   *slog.Logger
	now   func() time.Time
	trust map[string]bool
}

// ErrIdentityGone is what a remember-me load function returns (or wraps) when
// the remembered subject may no longer sign in: the user was deleted or
// disabled. The remembered login is then ended and the request is a 401. Any
// other error means the identity could not be loaded right now (a database is
// down): the request is a 503 and the remembered login is kept.
var ErrIdentityGone = errors.New("security: the remembered identity no longer exists or may not sign in")

// NewRememberMe builds a RememberMe. load turns a remembered subject back into
// an identity with current roles; return ErrIdentityGone to refuse it for good
// (see ErrIdentityGone). A nil store means an in-memory one.
func NewRememberMe(cfg RememberConfig, store RememberStore, load func(ctx context.Context, subject string) (graft.Identity, error), log *slog.Logger) (*RememberMe, error) {
	if load == nil {
		return nil, errors.New("security: remember-me needs a function that loads the identity of a subject")
	}
	if store == nil {
		store = NewMemoryRememberStore()
	}
	if log == nil {
		log = slog.Default()
	}
	if cfg.CookieName == "" {
		cfg.CookieName = "__Host-graft_remember"
	}
	if cfg.Lifetime <= 0 {
		cfg.Lifetime = 720 * time.Hour
	}
	if cfg.RotateAfter <= 0 {
		cfg.RotateAfter = time.Hour
	}
	if strings.HasPrefix(cfg.CookieName, "__Host-") && !cfg.Secure {
		return nil, fmt.Errorf("security: remember-me cookie %q has the __Host- prefix, which browsers only accept on Secure cookies", cfg.CookieName)
	}
	trust := map[string]bool{}
	for _, o := range cfg.TrustedOrigins {
		u, err := url.Parse(o)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("security: remember-me trusted origin %q must look like https://host[:port]", o)
		}
		trust[strings.ToLower(u.Scheme+"://"+u.Host)] = true
	}
	return &RememberMe{cfg: cfg, store: store, load: load, log: log, now: time.Now, trust: trust}, nil
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (m *RememberMe) cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: m.cfg.CookieName, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: m.cfg.Secure, SameSite: http.SameSiteStrictMode}
}

// Remember starts a remembered login for id and returns the cookie to send
// (as Sessions.Start does; a typed endpoint returns it with web.WithCookie).
// Call it from a login handler when the user ticked "remember me".
func (m *RememberMe) Remember(ctx context.Context, id graft.Identity) (*http.Cookie, error) {
	if id.Subject == "" {
		return nil, errors.New("security: remember-me needs an identity with a Subject")
	}
	series, err := randomToken()
	if err != nil {
		return nil, err
	}
	secret, err := randomToken()
	if err != nil {
		return nil, err
	}
	now := m.now()
	t := RememberToken{Subject: id.Subject, Hash: digest(secret), Created: now, Rotated: now, Expires: now.Add(m.cfg.Lifetime)}
	if err := m.store.Save(ctx, digest(series), t); err != nil {
		return nil, fmt.Errorf("security: saving remember-me token: %w", err)
	}
	return m.cookie(series+"."+secret, int(m.cfg.Lifetime.Seconds())), nil
}

// Forget ends the remembered login of the browser that sent this request (the
// cookie it carried, whichever source authenticated it) and returns a cookie
// that makes the browser forget it. It needs Middleware, which the module
// installs; without a remember-me cookie it only returns the clearing cookie.
func (m *RememberMe) Forget(ctx context.Context) (*http.Cookie, error) {
	if rot, _ := ctx.Value(rotationKey{}).(*rotation); rot != nil && rot.series != "" {
		if err := m.store.Delete(ctx, digest(rot.series)); err != nil {
			return nil, err
		}
	}
	return m.cookie("", -1), nil
}

// ForgetAll revokes every remembered login of subject (password change,
// "log out everywhere").
func (m *RememberMe) ForgetAll(ctx context.Context, subject string) error {
	return m.store.DeleteSubject(ctx, subject)
}

func (m *RememberMe) parse(r *http.Request) (series, secret string, ok bool) {
	c, err := r.Cookie(m.cfg.CookieName)
	if err != nil {
		return "", "", false
	}
	series, secret, ok = strings.Cut(c.Value, ".")
	if !ok || !validCookieValue(series) || !validCookieValue(secret) {
		return "", "", false
	}
	return series, secret, true
}

type rotationKey struct{}

// rotation carries a rotated cookie from the Authenticator to the response,
// and the series of the cookie the request carried (for Forget).
type rotation struct {
	series string
	mu     sync.Mutex
	cookie *http.Cookie
}

// Middleware must wrap the application so a rotated cookie reaches the client
// and Forget knows the browser's cookie; without it remember-me still
// authenticates but never rotates (the old token stays valid until expiry).
// The module installs it.
func (m *RememberMe) Middleware() web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rot := &rotation{}
			if series, _, ok := m.parse(r); ok {
				rot.series = series
			}
			next.ServeHTTP(&rotatingWriter{ResponseWriter: w, rot: rot}, r.WithContext(context.WithValue(r.Context(), rotationKey{}, rot)))
		})
	}
}

type rotatingWriter struct {
	http.ResponseWriter
	rot  *rotation
	done bool
}

func (w *rotatingWriter) flush() {
	if w.done {
		return
	}
	w.done = true
	w.rot.mu.Lock()
	c := w.rot.cookie
	w.rot.mu.Unlock()
	if c != nil {
		http.SetCookie(w.ResponseWriter, c)
	}
}

func (w *rotatingWriter) WriteHeader(code int) { w.flush(); w.ResponseWriter.WriteHeader(code) }
func (w *rotatingWriter) Write(b []byte) (int, error) {
	w.flush()
	return w.ResponseWriter.Write(b)
}
func (w *rotatingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Authenticator returns the remember-me source (register it with WithSource).
func (m *RememberMe) Authenticator() Authenticator { return AuthenticatorFunc(m.authenticate) }

func (m *RememberMe) authenticate(r *http.Request) (graft.Identity, bool, error) {
	series, secret, ok := m.parse(r)
	if !ok {
		return graft.Identity{}, false, nil
	}
	ctx := r.Context()
	key := digest(series)
	t, found, err := m.store.Load(ctx, key)
	if err != nil {
		return graft.Identity{}, false, Unavailable(fmt.Errorf("remember-me store: %w", err))
	}
	now := m.now()
	if !found || !t.Expires.After(now) {
		if found {
			_ = m.store.Delete(ctx, key)
		}
		return graft.Identity{}, false, nil
	}
	h := digest(secret)
	current := subtle.ConstantTimeCompare([]byte(h), []byte(t.Hash)) == 1
	previous := t.PrevHash != "" && subtle.ConstantTimeCompare([]byte(h), []byte(t.PrevHash)) == 1 && now.Sub(t.Rotated) <= m.cfg.Grace
	if !current && !previous {
		// A real series with a wrong secret: the cookie was copied and one of
		// the copies already rotated it. Revoke everything this user remembers.
		_ = m.store.DeleteSubject(ctx, t.Subject)
		m.log.LogAttrs(ctx, slog.LevelWarn, "security", slog.String("event", "remember_me_theft_suspected"), slog.String("subject", t.Subject))
		return graft.Identity{}, true, invalid("remember-me token reuse")
	}
	if unsafeMethod(r.Method) {
		if reason := m.originProblem(r); reason != "" {
			return graft.Identity{}, false, &csrfError{reason}
		}
	}
	id, err := m.load(ctx, t.Subject)
	if errors.Is(err, ErrIdentityGone) {
		_ = m.store.Delete(ctx, key)
		return graft.Identity{}, true, invalid("remembered user is no longer valid")
	}
	if err != nil {
		return graft.Identity{}, true, Unavailable(fmt.Errorf("remember-me: loading %q: %w", t.Subject, err))
	}
	if id.Subject == "" {
		id.Subject = t.Subject
	}
	if current && now.Sub(t.Rotated) > m.cfg.RotateAfter {
		m.rotate(ctx, r, key, series, t, h, now)
	}
	return id, true, nil
}

func (m *RememberMe) rotate(ctx context.Context, r *http.Request, key, series string, t RememberToken, oldHash string, now time.Time) {
	rot, _ := r.Context().Value(rotationKey{}).(*rotation)
	if rot == nil {
		return
	}
	secret, err := randomToken()
	if err != nil {
		return
	}
	t.PrevHash, t.Hash, t.Rotated, t.Expires = oldHash, digest(secret), now, now.Add(m.cfg.Lifetime)
	ok, err := m.store.Rotate(ctx, key, oldHash, t)
	if err != nil {
		m.log.LogAttrs(ctx, slog.LevelWarn, "security", slog.String("event", "remember_me_rotate_failed"), slog.String("reason", err.Error()))
		return
	}
	if !ok {
		return // a parallel request rotated first; its response carries the new cookie
	}
	rot.mu.Lock()
	rot.cookie = m.cookie(series+"."+secret, int(m.cfg.Lifetime.Seconds()))
	rot.mu.Unlock()
}

func (m *RememberMe) originProblem(r *http.Request) string {
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return "unsafe request authenticated by a remember-me cookie needs an Origin header"
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return "bad Origin"
	}
	if strings.EqualFold(u.Host, r.Host) || m.trust[strings.ToLower(u.Scheme+"://"+u.Host)] {
		return ""
	}
	return "origin " + origin + " is not trusted"
}
