package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
)

// LockoutConfig is "security.lockout": brute-force protection for logins.
//
//	security:
//	  lockout:
//	    max_failures: 5        # failed logins of one account within window before it is locked
//	    ip_max_failures: 50    # failed logins (any account, any credential) from one IP
//	    window: 15m
//	    duration: 15m          # the first lock; each further lock doubles it
//	    max_duration: 24h
//
// Experimental: brute-force lockout may change in a minor release.
type LockoutConfig struct {
	// Enabled turns brute-force lockout on for guessable credentials (passwords,
	// basic authentication).
	Enabled bool `default:"true"`
	// MaxFailures locks an account after this many failed logins within the
	// window, from any address.
	MaxFailures int `config:"max_failures" default:"5" validate:"min=1"`
	// IPMaxFailures locks a client address after this many failed logins within
	// the window, across accounts (password spraying).
	IPMaxFailures int `config:"ip_max_failures" default:"50" validate:"min=1"`
	// Window is the period over which failures are counted.
	Window time.Duration `default:"15m" validate:"min=1s"`
	// Duration is the first lock's length; each further lock of the same account
	// or address doubles it.
	Duration time.Duration `default:"15m" validate:"min=1s"`
	// MaxDuration caps how long one lock can last.
	MaxDuration time.Duration `config:"max_duration" default:"24h" validate:"min=1s"`
}

// LockoutStore keeps lockout state. A cache.Store satisfies it (Redis), so
// every instance sees the same counts; the default is in process. Counts
// updated by several instances at the same moment may lose an increment.
//
// Experimental: brute-force lockout may change in a minor release.
type LockoutStore interface {
	Get(ctx context.Context, key string) (value []byte, found bool, err error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Delete(ctx context.Context, key string) error
}

// WithLockoutStore keeps lockout state in s (shared by all instances).
//
// Experimental: brute-force lockout may change in a minor release.
func WithLockoutStore(s LockoutStore) ModuleOption {
	return func(o *moduleOpts) { o.lockoutStore = s }
}

// ErrLockedOut refuses a login (or any credentials) from a locked-out account
// or IP: 429 with Retry-After. It does not say whether the account exists.
//
// Experimental: brute-force lockout may change in a minor release.
var ErrLockedOut = errs.TooManyRequests("LOCKED_OUT", "too many failed attempts; try again later")

// Lockout counts failed logins per account and per client IP and locks them
// out for a while past a limit, doubling the lock each time it recurs. Use it
// around your own login check:
//
//	lk := sec.Lockout()
//	if err := lk.Check(r, in.Email); err != nil {
//	    return Token{}, err                         // 429 LOCKED_OUT, Retry-After
//	}
//	user, err := users.Verify(ctx, in.Email, in.Password)
//	if err != nil {
//	    lk.Failed(r, in.Email)
//	    return Token{}, errBadLogin
//	}
//	lk.Succeeded(r, in.Email)
//
// The guard applies it to the credentials it checks itself (API keys, Basic
// auth and your own authenticators; not signed tokens such as JWTs, whose
// failures are expiry far more often than guessing): an IP over its limit is
// refused before its credentials are checked.
//
// Experimental: brute-force lockout may change in a minor release.
type Lockout struct {
	cfg     LockoutConfig
	store   LockoutStore
	auditor *auditor
	now     func() time.Time
	mu      sync.Mutex // serialises read-modify-write on this instance
}

type lockState struct {
	Fails       int       `json:"f"`
	WindowStart time.Time `json:"w"`
	LockedUntil time.Time `json:"u"`
	Locks       int       `json:"l"` // locks so far, for doubling
}

func newLockout(cfg LockoutConfig, store LockoutStore, a *auditor) *Lockout {
	if store == nil {
		store = newMemLockStore()
	}
	return &Lockout{cfg: cfg, store: store, auditor: a, now: time.Now}
}

// Lockout returns the brute-force protection (security.lockout).
//
// Experimental: brute-force lockout may change in a minor release.
func (s *Security) Lockout() *Lockout { return s.lockout }

// keys are hashed: the store never holds account names or IPs in clear.
func lockKey(kind, v string) string {
	h := sha256.Sum256([]byte(kind + "\x00" + v))
	return "graft:lockout:" + hex.EncodeToString(h[:16])
}

func (l *Lockout) keys(r *http.Request, account string) []string {
	ip := clientIP(r, l.auditor.trustProxy, max(l.auditor.proxyHops, 1))
	keys := []string{lockKey("ip", rateKey(ip))}
	if account != "" {
		keys = append(keys, lockKey("account", account))
	}
	return keys
}

func (l *Lockout) load(ctx context.Context, key string) lockState {
	var st lockState
	if b, ok, err := l.store.Get(ctx, key); err == nil && ok {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (l *Lockout) save(ctx context.Context, key string, st lockState) {
	b, _ := json.Marshal(st)
	ttl := max(l.cfg.MaxDuration, l.cfg.Window) * 2 // forget an account that stays quiet
	_ = l.store.Set(ctx, key, b, ttl)
}

// Check returns ErrLockedOut (with Retry-After) when the account or the
// request's IP is locked out, nil otherwise; it changes nothing.
func (l *Lockout) Check(r *http.Request, account string) error {
	if l == nil || !l.cfg.Enabled {
		return nil
	}
	now := l.now()
	var until time.Time
	for _, k := range l.keys(r, account) {
		if st := l.load(r.Context(), k); st.LockedUntil.After(now) && st.LockedUntil.After(until) {
			until = st.LockedUntil
		}
	}
	if until.IsZero() {
		return nil
	}
	l.auditor.record(r.Context(), r, AuditEvent{Type: AuditLockedOutRequestRefused, Subject: account})
	return lockedOut(until.Sub(now))
}

// lockedNow is Check without recording a refusal.
func (l *Lockout) lockedNow(r *http.Request, account string) error {
	now := l.now()
	var until time.Time
	for _, k := range l.keys(r, account) {
		if st := l.load(r.Context(), k); st.LockedUntil.After(now) && st.LockedUntil.After(until) {
			until = st.LockedUntil
		}
	}
	if until.IsZero() {
		return nil
	}
	return lockedOut(until.Sub(now))
}

func lockedOut(wait time.Duration) error {
	secs := max(1, int(math.Ceil(wait.Seconds())))
	return headerError{err: ErrLockedOut, h: http.Header{"Retry-After": {strconv.Itoa(secs)}}}
}

// Failed records a failed login for the account (may be empty: the IP alone)
// and the request's IP, locking either out past its limit.
func (l *Lockout) Failed(r *http.Request, account string) {
	if l == nil || !l.cfg.Enabled {
		return
	}
	l.auditor.record(r.Context(), r, AuditEvent{Type: AuditLoginFailed, Subject: account})
	l.fail(r, account)
}

// fail counts a failure without recording a login event (the guard records
// its own authentication_failed).
func (l *Lockout) fail(r *http.Request, account string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for i, k := range l.keys(r, account) {
		limit := l.cfg.IPMaxFailures
		if i == 1 {
			limit = l.cfg.MaxFailures
		}
		st := l.load(r.Context(), k)
		if now.Sub(st.WindowStart) > l.cfg.Window {
			st.Fails, st.WindowStart = 0, now
		}
		st.Fails++
		if st.Fails >= limit && !st.LockedUntil.After(now) {
			d := l.cfg.Duration << min(st.Locks, 20)
			if d > l.cfg.MaxDuration || d <= 0 {
				d = l.cfg.MaxDuration
			}
			st.LockedUntil, st.Locks, st.Fails, st.WindowStart = now.Add(d), st.Locks+1, 0, now
			what := "ip"
			if i == 1 {
				what = "account"
			}
			l.auditor.record(r.Context(), r, AuditEvent{Type: AuditLockedOut, Subject: account,
				Details: map[string]string{"key": what, "duration": d.String()}})
		}
		l.save(r.Context(), k, st)
	}
}

// Succeeded records a successful login: the account's failures are forgotten
// (the IP's are kept, so one valid account does not reset a password spray).
func (l *Lockout) Succeeded(r *http.Request, account string) {
	if l == nil || !l.cfg.Enabled {
		return
	}
	l.auditor.record(r.Context(), r, AuditEvent{Type: AuditLoginSucceeded, Subject: account})
	if account == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	k := lockKey("account", account)
	st := l.load(r.Context(), k)
	st.Fails = 0 // Locks stays: a recurrence still gets a longer lock
	l.save(r.Context(), k, st)
}

// memLockStore is the default, in-process store.
type memLockStore struct {
	mu sync.Mutex
	m  map[string]memLock
}

type memLock struct {
	v       []byte
	expires time.Time
}

func newMemLockStore() *memLockStore { return &memLockStore{m: map[string]memLock{}} }

func (s *memLockStore) Get(_ context.Context, k string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[k]
	if !ok || time.Now().After(e.expires) {
		return nil, false, nil
	}
	return e.v, true, nil
}

func (s *memLockStore) Set(_ context.Context, k string, v []byte, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.m) > 100_000 { // bounded under a flood of addresses: drop expired, then anything
		now := time.Now()
		for key, e := range s.m {
			if now.After(e.expires) || len(s.m) > 90_000 {
				delete(s.m, key)
			}
		}
	}
	s.m[k] = memLock{v: append([]byte(nil), v...), expires: time.Now().Add(ttl)}
	return nil
}

func (s *memLockStore) Delete(_ context.Context, k string) error {
	s.mu.Lock()
	delete(s.m, k)
	s.mu.Unlock()
	return nil
}
