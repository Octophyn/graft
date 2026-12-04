package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Secrets from secret managers and files.
//
// A string value in a configuration file may reference a secret instead of
// holding it:
//
//	database:
//	  dsn: ${awssm://prod/shop/db#dsn}         # AWS Secrets Manager (with secrets/aws)
//	security:
//	  jwt:
//	    secret: ${file:///run/secrets/jwt}     # a mounted secret file (built in)
//
// The part before "://" names a SecretSource registered for that scheme; the
// rest (up to "#") is passed to it. "#field" picks one field of a secret
// that is a JSON object. file:// is built in: the file's content, without one
// trailing newline. A value read from a secret is always masked (in Explain,
// errors and logs), whatever its field's tag says.
//
// A secret is fetched when a key that uses it is first bound, at most once
// however many keys use it, and an error stops the bind: a secret that cannot
// be fetched never falls through to a value from a lower layer. RefreshSecrets
// fetches them again (the application does it every secrets.refresh_interval)
// and, when one changed, applies the change like Reload, all or nothing, then
// tells OnSecretRotation subscribers.

// SecretSource fetches secrets for one scheme.
//
// Experimental: the secret-source API may change in a minor release.
type SecretSource interface {
	// Fetch returns the secret ref names: the reference without "scheme://"
	// and without "#field" (a "?version=..." query, if any, is kept).
	Fetch(ctx context.Context, ref string) (SecretValue, error)
}

// SecretSourceFunc adapts a function to SecretSource.
//
// Experimental: the secret-source API may change in a minor release.
type SecretSourceFunc func(ctx context.Context, ref string) (SecretValue, error)

// Fetch implements SecretSource.
func (f SecretSourceFunc) Fetch(ctx context.Context, ref string) (SecretValue, error) {
	return f(ctx, ref)
}

// SecretValue is a fetched secret.
//
// Experimental: the secret-source API may change in a minor release.
type SecretValue struct {
	Value string
	// TTL, when positive, is how long the value stays valid (a lease, a
	// short-lived credential): it is fetched again at two thirds of it, sooner
	// than the refresh interval if need be.
	TTL time.Duration
}

// SecretSettings tune fetching and refreshing. Zero fields keep their defaults.
//
// Experimental: the secret-source API may change in a minor release.
type SecretSettings struct {
	FetchTimeout    time.Duration // one fetch (default 10s)
	StartupTimeout  time.Duration // retrying the first fetch of a secret (default 30s)
	RefreshInterval time.Duration // how often secrets are fetched again (default 5m)
	RotationGrace   time.Duration // how long a replaced secret stays accepted where that applies (default 5m)
}

// SecretRotation tells OnSecretRotation subscribers what changed.
//
// Experimental: the secret-source API may change in a minor release.
type SecretRotation struct {
	Refs  []string      // the references whose value changed ("scheme://ref")
	Grace time.Duration // how long to keep accepting a replaced value (SecretSettings.RotationGrace)
}

type secretEntry struct {
	value   string
	fetched time.Time
	ttl     time.Duration // a lease, when the source gave one
}

type secretStore struct {
	mu       sync.Mutex
	sources  map[string]SecretSource
	cache    map[string]*secretEntry // by "scheme://ref" (no #field)
	settings SecretSettings
	hooks    map[int]func(SecretRotation)
	nextHook int
	now      func() time.Time
}

func newSecretStore() *secretStore {
	s := &secretStore{sources: map[string]SecretSource{}, cache: map[string]*secretEntry{}, hooks: map[int]func(SecretRotation){}, now: time.Now}
	s.sources["file"] = SecretSourceFunc(fileSecret)
	s.settings = SecretSettings{FetchTimeout: 10 * time.Second, StartupTimeout: 30 * time.Second, RefreshInterval: 5 * time.Minute, RotationGrace: 5 * time.Minute}
	return s
}

func (c *Config) secrets() *secretStore {
	if c.shared == nil {
		return nil
	}
	c.shared.mu.Lock()
	defer c.shared.mu.Unlock()
	if c.shared.secrets == nil {
		c.shared.secrets = newSecretStore()
	}
	return c.shared.secrets
}

// SetSecretSource registers the source for scheme ("awssm", "vault", ...),
// replacing any earlier one. Register sources before binding the keys that
// use them.
//
// Experimental: the secret-source API may change in a minor release.
func (c *Config) SetSecretSource(scheme string, s SecretSource) error {
	if !validScheme(scheme) {
		return fmt.Errorf("config: invalid secret scheme %q (lowercase letters, digits, '+', '-', '.')", scheme)
	}
	if s == nil {
		return fmt.Errorf("config: no secret source for scheme %q", scheme)
	}
	st := c.secrets()
	st.mu.Lock()
	st.sources[scheme] = s
	st.mu.Unlock()
	return nil
}

// ConfigureSecrets changes how secrets are fetched and refreshed.
//
// Experimental: the secret-source API may change in a minor release.
func (c *Config) ConfigureSecrets(s SecretSettings) {
	st := c.secrets()
	st.mu.Lock()
	defer st.mu.Unlock()
	if s.FetchTimeout > 0 {
		st.settings.FetchTimeout = s.FetchTimeout
	}
	if s.StartupTimeout > 0 {
		st.settings.StartupTimeout = s.StartupTimeout
	}
	if s.RefreshInterval > 0 {
		st.settings.RefreshInterval = s.RefreshInterval
	}
	if s.RotationGrace > 0 {
		st.settings.RotationGrace = s.RotationGrace
	}
}

// SecretSettingsInUse returns the settings in force.
//
// Experimental: the secret-source API may change in a minor release.
func (c *Config) SecretSettingsInUse() SecretSettings {
	st := c.secrets()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.settings
}

// SecretRefs lists the secret references fetched so far ("scheme://ref").
//
// Experimental: the secret-source API may change in a minor release.
func (c *Config) SecretRefs() []string {
	st := c.secrets()
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]string, 0, len(st.cache))
	for r := range st.cache {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// OnSecretRotation registers fn to run after a refresh that changed secret
// values has been applied (after the Dynamic values and OnReload hooks). A
// component that bound a secret at startup rebinds its section there and
// switches to the new value. The returned function unregisters fn.
//
// Experimental: the secret-source API may change in a minor release.
func (c *Config) OnSecretRotation(fn func(SecretRotation)) (stop func()) {
	if c.shared == nil || fn == nil {
		return func() {}
	}
	st := c.secrets()
	st.mu.Lock()
	id := st.nextHook
	st.nextHook++
	st.hooks[id] = fn
	st.mu.Unlock()
	return func() {
		st.mu.Lock()
		delete(st.hooks, id)
		st.mu.Unlock()
	}
}

// resolve returns the value of a reference ("scheme://ref#field"), fetching
// the secret on first use.
func (st *secretStore) resolve(full string) (string, error) {
	base, field, _ := strings.Cut(full, "#")
	scheme, ref, _ := strings.Cut(base, "://")
	st.mu.Lock()
	e := st.cache[base]
	src := st.sources[scheme]
	set := st.settings
	st.mu.Unlock()
	if e == nil {
		if src == nil {
			return "", fmt.Errorf("no secret source for %s:// (is its module installed?)", scheme)
		}
		v, err := fetchWithRetry(src, ref, set)
		if err != nil {
			return "", fmt.Errorf("fetching %s: %w", base, err)
		}
		e = &secretEntry{value: v.Value, fetched: st.now(), ttl: v.TTL}
		st.mu.Lock()
		if cur := st.cache[base]; cur != nil {
			e = cur // fetched meanwhile by another bind
		} else {
			st.cache[base] = e
		}
		st.mu.Unlock()
	}
	st.mu.Lock()
	value := e.value
	st.mu.Unlock()
	return selectField(base, value, field)
}

// due is when e is fetched again: after the refresh interval in force, or at
// two thirds of its lease if that comes first.
func (e *secretEntry) due(set SecretSettings) time.Time {
	every := set.RefreshInterval
	if e.ttl > 0 && e.ttl*2/3 < every {
		every = max(e.ttl*2/3, time.Second)
	}
	return e.fetched.Add(every)
}

// fetchWithRetry is the first fetch of a secret: retried with backoff for up
// to StartupTimeout, as the network or an identity may take a moment.
func fetchWithRetry(src SecretSource, ref string, set SecretSettings) (SecretValue, error) {
	deadline := time.Now().Add(set.StartupTimeout)
	wait := 200 * time.Millisecond
	for {
		ctx, cancel := context.WithTimeout(context.Background(), set.FetchTimeout)
		v, err := src.Fetch(ctx, ref)
		cancel()
		if err == nil {
			return v, nil
		}
		var perm *PermanentSecretError
		if errors.As(err, &perm) || time.Now().Add(wait).After(deadline) {
			return SecretValue{}, err
		}
		time.Sleep(wait)
		wait = min(wait*2, 5*time.Second)
	}
}

// PermanentSecretError marks a fetch error that retrying cannot fix (the
// secret does not exist, access is denied): the first fetch gives up at once.
//
// Experimental: the secret-source API may change in a minor release.
type PermanentSecretError struct{ Err error }

// Error implements error.
func (e *PermanentSecretError) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error.
func (e *PermanentSecretError) Unwrap() error { return e.Err }

// selectField returns value, or one field of it when value is a JSON object.
func selectField(base, value, field string) (string, error) {
	if field == "" {
		return value, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &obj); err != nil {
		return "", fmt.Errorf("%s is not a JSON object, so #%s cannot be selected", base, field)
	}
	raw, ok := obj[field]
	if !ok {
		return "", fmt.Errorf("%s has no field %q", base, field)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	return string(raw), nil // a number, bool, object or array: its JSON text
}

// RefreshSecrets fetches again every secret that is due and, when values
// changed, applies them like Reload: every Dynamic value is rebound and
// validated against them, all or nothing, then the OnReload hooks and the
// OnSecretRotation subscribers run. A secret that cannot be fetched keeps its
// last value (the error is returned; the next refresh tries again).
//
// Experimental: the secret-source API may change in a minor release.
func (c *Config) RefreshSecrets(ctx context.Context) error {
	if c.shared == nil {
		return nil
	}
	st := c.secrets()
	st.mu.Lock()
	now := st.now()
	set := st.settings
	due := map[string]SecretSource{}
	for base, e := range st.cache {
		if !now.Before(e.due(set)) {
			scheme, _, _ := strings.Cut(base, "://")
			due[base] = st.sources[scheme]
		}
	}
	st.mu.Unlock()
	if len(due) == 0 {
		return nil
	}
	var errs []error
	changed := map[string]SecretValue{}
	fetched := map[string]SecretValue{}
	for base, src := range due {
		if src == nil {
			continue
		}
		_, ref, _ := strings.Cut(base, "://")
		fctx, cancel := context.WithTimeout(ctx, set.FetchTimeout)
		v, err := src.Fetch(fctx, ref)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("refreshing %s (keeping the previous value): %w", base, err))
			continue
		}
		fetched[base] = v
	}
	st.mu.Lock()
	for base, v := range fetched {
		e := st.cache[base]
		e.fetched, e.ttl = st.now(), v.TTL
		if e.value != v.Value {
			changed[base] = v
		}
	}
	st.mu.Unlock()
	if len(changed) == 0 {
		return errors.Join(errs...)
	}
	swap := func() (func(), error) {
		st.mu.Lock()
		old := map[string]string{}
		for base, v := range changed {
			old[base] = st.cache[base].value
			st.cache[base].value = v.Value
		}
		st.mu.Unlock()
		return func() {
			st.mu.Lock()
			for base, v := range old {
				st.cache[base].value = v
			}
			st.mu.Unlock()
		}, nil
	}
	if err := c.reloadWith(swap); err != nil {
		return errors.Join(append(errs, fmt.Errorf("config: rotated secrets rejected, keeping the previous values: %w", err))...)
	}
	rot := SecretRotation{Grace: set.RotationGrace}
	for base := range changed {
		rot.Refs = append(rot.Refs, base)
	}
	sort.Strings(rot.Refs)
	st.mu.Lock()
	ids := make([]int, 0, len(st.hooks))
	for id := range st.hooks {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	var calls []func()
	for _, id := range ids {
		fn := st.hooks[id]
		calls = append(calls, func() { fn(rot) })
	}
	st.mu.Unlock()
	if err := runCallbacks(calls); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// fileSecret is the built-in file:// source.
func fileSecret(_ context.Context, path string) (SecretValue, error) {
	if path == "" {
		return SecretValue{}, &PermanentSecretError{errors.New("file:// needs a path, as in file:///run/secrets/name")}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return SecretValue{}, &PermanentSecretError{err}
		}
		return SecretValue{}, err
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	return SecretValue{Value: s}, nil
}

// secretRef reports whether a placeholder body is a secret reference.
func secretRef(body string) bool {
	scheme, rest, ok := strings.Cut(body, "://")
	return ok && rest != "" && validScheme(scheme)
}

func validScheme(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}
