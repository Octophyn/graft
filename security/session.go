package security

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// SessionConfig is the "security.session" configuration section: browser
// sessions held in a server-side store and referenced by an opaque cookie.
//
//	security:
//	  session:
//	    enabled: true
//	    idle_timeout: 30m
//	    absolute_timeout: 12h
type SessionConfig struct {
	// Enabled turns sessions on: a "session" authentication source and, with
	// CSRF, protection of unsafe methods. Without a store from WithSessionStore
	// the sessions live in this process's memory (one replica only).
	Enabled bool `default:"false"`
	// CookieName is the session cookie. The default "__Host-" prefix makes
	// browsers insist on Secure, Path=/ and no Domain, which stops a sibling
	// subdomain from planting a session cookie. With Secure off (local HTTP) use
	// a name without the prefix.
	CookieName string `config:"cookie_name" default:"__Host-graft_session"`
	// Secure sets the cookie's Secure flag: it is only sent over HTTPS. Turn it
	// off only for local development over plain HTTP.
	Secure bool `default:"true"`
	// SameSite is "lax" (the default: sent on top-level navigations), "strict" or
	// "none" (needs Secure; weakens CSRF protection to the token alone).
	SameSite string `config:"same_site" default:"lax" validate:"oneof=lax strict none"`
	// IdleTimeout ends a session that was not used for this long.
	IdleTimeout time.Duration `config:"idle_timeout" default:"30m" validate:"min=1m"`
	// AbsoluteTimeout ends a session this long after login, however active.
	AbsoluteTimeout time.Duration `config:"absolute_timeout" default:"12h" validate:"min=1m"`
	// CSRF requires a matching token header on POST, PUT, PATCH and DELETE
	// requests authenticated by a session cookie (and checks their Origin).
	// Requests authenticated by a bearer token or API key are not affected:
	// browsers do not attach those on their own.
	CSRF bool `default:"true"`
	// MaxSessions limits how many sessions one subject may hold; logging in
	// beyond it ends the oldest. 0 (the default) means no limit. The store must
	// implement SubjectSessionStore.
	MaxSessions int `config:"max_sessions" default:"0" validate:"min=0"`
	// CSRFHeader carries the token.
	CSRFHeader string `config:"csrf_header" default:"X-CSRF-Token"`
	// TrustedOrigins are origins (https://app.example.com) other than the
	// service's own that may send unsafe requests, for a front end on another
	// host. They should match security.cors.allowed_origins.
	TrustedOrigins []string `config:"trusted_origins"`
}

// SessionData is what a store keeps for one session.
type SessionData struct {
	Subject  string
	Roles    []string
	Scopes   []string
	Claims   map[string]any
	CSRF     string
	Created  time.Time
	LastSeen time.Time
}

// SessionStore keeps sessions on the server. Keys are SHA-256 digests of the
// cookie value, never the cookie value itself, so a leaked store cannot be
// replayed as logins. Implementations must be safe for concurrent use and
// drop an entry after ttl.
type SessionStore interface {
	Load(ctx context.Context, key string) (SessionData, bool, error)
	Save(ctx context.Context, key string, d SessionData, ttl time.Duration) error
	// Touch records activity on an existing session: it sets LastSeen and the
	// remaining lifetime, and must do nothing when the key no longer exists, so
	// a request that was in flight during logout cannot bring the session back.
	Touch(ctx context.Context, key string, lastSeen time.Time, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}

// SessionInfo identifies one stored session of a subject.
type SessionInfo struct {
	Key     string
	Created time.Time
}

// SubjectSessionStore is a SessionStore that can list a subject's sessions,
// which MaxSessions and Sessions.EndAll need. A store that cannot (a plain
// key-value cache) simply omits it.
type SubjectSessionStore interface {
	SessionStore
	// SessionsOf returns the live sessions of subject.
	SessionsOf(ctx context.Context, subject string) ([]SessionInfo, error)
}

// MemorySessionStore is an in-process SessionStore: sessions are lost on
// restart and not shared between replicas. It suits development and a single
// instance; use a shared store (Redis, a database) for more.
type MemorySessionStore struct {
	mu    sync.Mutex
	m     map[string]memSession
	saves int
	now   func() time.Time
}

type memSession struct {
	d       SessionData
	expires time.Time
}

// NewMemorySessionStore returns an empty in-memory store.
func NewMemorySessionStore() *MemorySessionStore {
	return &MemorySessionStore{m: map[string]memSession{}, now: time.Now}
}

func cloneSession(d SessionData) SessionData {
	d.Roles, d.Scopes, d.Claims = slices.Clone(d.Roles), slices.Clone(d.Scopes), maps.Clone(d.Claims)
	return d
}

// Load implements SessionStore.
func (s *MemorySessionStore) Load(_ context.Context, key string) (SessionData, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok {
		return SessionData{}, false, nil
	}
	if !e.expires.After(s.now()) {
		delete(s.m, key)
		return SessionData{}, false, nil
	}
	return cloneSession(e.d), true, nil
}

// Save implements SessionStore. Expired entries are swept every 1,024 saves, so
// abandoned sessions do not accumulate.
func (s *MemorySessionStore) Save(_ context.Context, key string, d SessionData, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.m[key] = memSession{cloneSession(d), now.Add(ttl)}
	if s.saves++; s.saves%1024 == 0 {
		for k, e := range s.m {
			if !e.expires.After(now) {
				delete(s.m, k)
			}
		}
	}
	return nil
}

// Touch implements SessionStore.
func (s *MemorySessionStore) Touch(_ context.Context, key string, lastSeen time.Time, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok || !e.expires.After(s.now()) {
		return nil
	}
	e.d.LastSeen = lastSeen
	e.expires = s.now().Add(ttl)
	s.m[key] = e
	return nil
}

// Delete implements SessionStore.
func (s *MemorySessionStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
	return nil
}

// SessionsOf implements SubjectSessionStore.
func (s *MemorySessionStore) SessionsOf(_ context.Context, subject string) ([]SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []SessionInfo
	for k, e := range s.m {
		if e.d.Subject == subject && e.expires.After(now) {
			out = append(out, SessionInfo{Key: k, Created: e.d.Created})
		}
	}
	return out, nil
}

// Len returns how many sessions are held, expired ones included until swept.
func (s *MemorySessionStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// sessionClaim is the Identity.Claims key that holds the session's store key
// (a digest, not the cookie value).
const sessionClaim = "session"

var errCSRF = errs.Forbidden("CSRF_FAILED", "the request failed the cross-site request forgery check")

// csrfError carries a CSRF rejection out of an Authenticator, so the guard
// answers 403 instead of 401.
type csrfError struct{ reason string }

func (e *csrfError) Error() string { return "csrf: " + e.reason }

// Sessions creates, authenticates and ends browser sessions.
//
// Login (any handler that has verified credentials) calls Start and sends the
// returned cookie; the session is then an authentication source named
// "session". The client must send the returned CSRF token in a header on unsafe
// requests; CSRFToken re-issues it (for a page reload).
type Sessions struct {
	cfg   SessionConfig
	store SessionStore
	log   *slog.Logger
	now   func() time.Time
	same  http.SameSite
	trust map[string]bool
}

// NewSessions builds Sessions. A nil store means an in-memory one.
func NewSessions(cfg SessionConfig, store SessionStore, log *slog.Logger) (*Sessions, error) {
	if store == nil {
		store = NewMemorySessionStore()
	}
	if log == nil {
		log = slog.Default()
	}
	if cfg.CookieName == "" {
		cfg.CookieName = "__Host-graft_session"
	}
	if cfg.CSRFHeader == "" {
		cfg.CSRFHeader = "X-CSRF-Token"
	}
	if cfg.IdleTimeout <= 0 || cfg.AbsoluteTimeout <= 0 {
		return nil, errors.New("security: session idle_timeout and absolute_timeout must be positive")
	}
	if strings.HasPrefix(cfg.CookieName, "__Host-") && !cfg.Secure {
		return nil, fmt.Errorf("security: session cookie %q has the __Host- prefix, which browsers only accept on Secure cookies: set security.session.secure or use another cookie_name for plain-HTTP development", cfg.CookieName)
	}
	if cfg.MaxSessions < 0 {
		return nil, errors.New("security: session max_sessions cannot be negative")
	}
	if _, ok := store.(SubjectSessionStore); cfg.MaxSessions > 0 && !ok {
		return nil, errors.New("security: session max_sessions needs a store that implements SubjectSessionStore")
	}
	s := &Sessions{cfg: cfg, store: store, log: log, now: time.Now, trust: map[string]bool{}}
	switch strings.ToLower(cfg.SameSite) {
	case "", "lax":
		s.same = http.SameSiteLaxMode
	case "strict":
		s.same = http.SameSiteStrictMode
	case "none":
		if !cfg.Secure {
			return nil, errors.New("security: session same_site none requires secure")
		}
		s.same = http.SameSiteNoneMode
	default:
		return nil, fmt.Errorf("security: session same_site %q is not lax, strict or none", cfg.SameSite)
	}
	for _, o := range cfg.TrustedOrigins {
		u, err := url.Parse(o)
		if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" && u.Path != "/" {
			return nil, fmt.Errorf("security: session trusted origin %q must look like https://host[:port]", o)
		}
		s.trust[strings.ToLower(u.Scheme+"://"+u.Host)] = true
	}
	return s, nil
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func storeKey(cookieValue string) string {
	sum := sha256.Sum256([]byte(cookieValue))
	return hex.EncodeToString(sum[:])
}

// validCookieValue rejects anything that is not a token this package issued,
// before it reaches the store.
func validCookieValue(v string) bool {
	if len(v) != 43 {
		return false
	}
	for _, c := range []byte(v) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *Sessions) cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: s.cfg.CookieName, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.cfg.Secure, SameSite: s.same}
}

// Start creates a session for id and returns the cookie to send and the CSRF
// token for the client. It always issues a new session identifier, so an
// identifier an attacker planted before login is worthless (session fixation).
// If ctx belongs to a request that already has a session, that session is
// ended.
func (s *Sessions) Start(ctx context.Context, id graft.Identity) (*http.Cookie, string, error) {
	if id.Subject == "" {
		return nil, "", errors.New("security: a session needs an identity with a Subject")
	}
	if old, ok := graft.IdentityFrom(ctx); ok {
		if key, _ := old.Claims[sessionClaim].(string); key != "" {
			_ = s.store.Delete(ctx, key)
		}
	}
	if err := s.enforceLimit(ctx, id.Subject); err != nil {
		return nil, "", err
	}
	value, err := randomToken()
	if err != nil {
		return nil, "", err
	}
	csrf, err := randomToken()
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	claims := maps.Clone(id.Claims)
	delete(claims, sessionClaim)
	d := SessionData{Subject: id.Subject, Roles: id.Roles, Scopes: id.Scopes, Claims: claims, CSRF: csrf, Created: now, LastSeen: now}
	if err := s.store.Save(ctx, storeKey(value), d, s.ttl(d, now)); err != nil {
		return nil, "", fmt.Errorf("security: saving the session: %w", err)
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, "security", slog.String("event", "session_started"), slog.String("subject", id.Subject))
	return s.cookie(value, int(s.cfg.AbsoluteTimeout.Seconds())), csrf, nil
}

// endCookieSession ends the session r's cookie names, if any.
func (s *Sessions) endCookieSession(r *http.Request) {
	if c, err := r.Cookie(s.cfg.CookieName); err == nil && validCookieValue(c.Value) {
		_ = s.store.Delete(r.Context(), storeKey(c.Value))
	}
}

// enforceLimit ends the oldest sessions of subject so that one more fits.
func (s *Sessions) enforceLimit(ctx context.Context, subject string) error {
	if s.cfg.MaxSessions <= 0 {
		return nil
	}
	list, err := s.store.(SubjectSessionStore).SessionsOf(ctx, subject)
	if err != nil {
		return fmt.Errorf("security: listing sessions: %w", err)
	}
	if len(list) < s.cfg.MaxSessions {
		return nil
	}
	slices.SortFunc(list, func(a, b SessionInfo) int { return a.Created.Compare(b.Created) })
	for _, old := range list[:len(list)-s.cfg.MaxSessions+1] {
		if err := s.store.Delete(ctx, old.Key); err != nil {
			return fmt.Errorf("security: ending an old session: %w", err)
		}
	}
	return nil
}

// EndAll ends every session of subject ("log out everywhere"), for a password
// change or a suspected compromise. It needs a store that implements
// SubjectSessionStore and returns how many sessions it ended.
func (s *Sessions) EndAll(ctx context.Context, subject string) (int, error) {
	st, ok := s.store.(SubjectSessionStore)
	if !ok {
		return 0, errors.New("security: the session store cannot list a subject's sessions")
	}
	list, err := st.SessionsOf(ctx, subject)
	if err != nil {
		return 0, err
	}
	for _, e := range list {
		if err := s.store.Delete(ctx, e.Key); err != nil {
			return 0, err
		}
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, "security", slog.String("event", "sessions_ended_all"), slog.String("subject", subject), slog.Int("count", len(list)))
	return len(list), nil
}

// End deletes the caller's session and returns a cookie that makes the browser
// forget it. It is not an error to call it without a session.
func (s *Sessions) End(ctx context.Context) (*http.Cookie, error) {
	if id, ok := graft.IdentityFrom(ctx); ok {
		if key, _ := id.Claims[sessionClaim].(string); key != "" {
			if err := s.store.Delete(ctx, key); err != nil {
				return nil, fmt.Errorf("security: deleting the session: %w", err)
			}
			s.log.LogAttrs(ctx, slog.LevelInfo, "security", slog.String("event", "session_ended"), slog.String("subject", id.Subject))
		}
	}
	return s.cookie("", -1), nil
}

// CSRFToken returns the CSRF token of the caller's session, for a page that
// needs it again after a reload.
func (s *Sessions) CSRFToken(ctx context.Context) (string, error) {
	id, ok := graft.IdentityFrom(ctx)
	if !ok {
		return "", errUnauthenticated
	}
	key, _ := id.Claims[sessionClaim].(string)
	if key == "" {
		return "", errs.BadRequest("NO_SESSION", "the caller is not authenticated by a session")
	}
	d, found, err := s.store.Load(ctx, key)
	if err != nil {
		return "", err
	}
	if !found {
		return "", errUnauthenticated
	}
	return d.CSRF, nil
}

// ttl is how long the store keeps d: until it would be idle or hit the
// absolute limit, whichever is first.
func (s *Sessions) ttl(d SessionData, now time.Time) time.Duration {
	left := d.Created.Add(s.cfg.AbsoluteTimeout).Sub(now)
	return min(s.cfg.IdleTimeout, left)
}

// Authenticator returns the "session" authentication source (see WithSessions).
func (s *Sessions) Authenticator() Authenticator { return AuthenticatorFunc(s.authenticate) }

// authenticate recognises a session cookie. A missing, malformed, unknown or
// expired session is "no credentials", not an error: browsers keep sending
// stale cookies, and an open page must still load. The CSRF check rejects with
// a 403.
func (s *Sessions) authenticate(r *http.Request) (graft.Identity, bool, error) {
	c, err := r.Cookie(s.cfg.CookieName)
	if err != nil || !validCookieValue(c.Value) {
		return graft.Identity{}, false, nil
	}
	key := storeKey(c.Value)
	d, found, err := s.store.Load(r.Context(), key)
	if err != nil {
		return graft.Identity{}, false, Unavailable(fmt.Errorf("session store: %w", err))
	}
	now := s.now()
	if !found || now.Sub(d.LastSeen) > s.cfg.IdleTimeout || now.Sub(d.Created) > s.cfg.AbsoluteTimeout {
		if found {
			_ = s.store.Delete(r.Context(), key)
		}
		return graft.Identity{}, false, nil
	}
	if s.cfg.CSRF && unsafeMethod(r.Method) {
		if reason := s.csrfProblem(r, d); reason != "" {
			return graft.Identity{}, false, &csrfError{reason}
		}
	}
	// Keep an active session alive, writing at most once per tenth of the idle window.
	if now.Sub(d.LastSeen) > s.cfg.IdleTimeout/10 {
		if err := s.store.Touch(r.Context(), key, now, s.ttl(d, now)); err != nil {
			s.log.LogAttrs(r.Context(), slog.LevelWarn, "security", slog.String("event", "session_touch_failed"), slog.String("reason", err.Error()))
		}
	}
	claims := maps.Clone(d.Claims)
	if claims == nil {
		claims = map[string]any{}
	}
	claims[sessionClaim] = key
	return graft.Identity{Subject: d.Subject, Roles: slices.Clone(d.Roles), Scopes: slices.Clone(d.Scopes), Claims: claims}, true, nil
}

func unsafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	}
	return true
}

// csrfProblem returns why the request fails the CSRF check, or "".
//
// Two independent layers: the header token must match the session's (a cross
// site page cannot read it), and an Origin or Referer, when the browser sends
// one, must be this service or a trusted origin.
func (s *Sessions) csrfProblem(r *http.Request, d SessionData) string {
	got := r.Header.Get(s.cfg.CSRFHeader)
	if got == "" {
		return "missing " + s.cfg.CSRFHeader + " header"
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(d.CSRF)) != 1 {
		return "token mismatch"
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		if ref := r.Header.Get("Referer"); origin == "" && ref != "" {
			if u, err := url.Parse(ref); err == nil {
				origin = u.Scheme + "://" + u.Host
			}
		}
	}
	if origin == "null" {
		return "opaque origin"
	}
	if origin != "" && !s.sameOrigin(r, origin) {
		return "origin " + origin + " is not trusted"
	}
	return ""
}

func (s *Sessions) sameOrigin(r *http.Request, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	return s.trust[strings.ToLower(u.Scheme+"://"+u.Host)]
}
