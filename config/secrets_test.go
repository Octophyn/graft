package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSource is a secret manager in memory.
type fakeSource struct {
	mu      sync.Mutex
	values  map[string]string
	ttl     time.Duration
	fetches atomic.Int32
	fail    error
}

func (f *fakeSource) Fetch(_ context.Context, ref string) (SecretValue, error) {
	f.fetches.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return SecretValue{}, f.fail
	}
	v, ok := f.values[ref]
	if !ok {
		return SecretValue{}, &PermanentSecretError{errors.New("no such secret " + ref)}
	}
	return SecretValue{Value: v, TTL: f.ttl}, nil
}

func (f *fakeSource) set(ref, v string) { f.mu.Lock(); f.values[ref] = v; f.mu.Unlock() }

func loadWith(t *testing.T, files map[string]string) *Config {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := Load(Options{Dir: dir, Profile: "prod", LookupEnv: func(k string) (string, bool) {
		if k == "PLAIN" {
			return "from-env", true
		}
		return "", false
	}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type dbSection struct {
	DSN      string
	User     string
	Password string `secret:"true"`
	Pool     int    `default:"4"`
}

func TestSecretReferencesResolveAndAreMasked(t *testing.T) {
	secretFile := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(secretFile, []byte("s3cret-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := loadWith(t, map[string]string{"config-prod.yaml": `
db:
  dsn: postgres://app:${mem://db#password}@db:5432/app
  user: ${mem://db#user}
  password: ${file://` + secretFile + `}
`})
	src := &fakeSource{values: map[string]string{"db": `{"user":"app","password":"p@ss","port":5432}`}}
	if err := c.SetSecretSource("mem", src); err != nil {
		t.Fatal(err)
	}
	got, err := Bind[dbSection](c, "db")
	if err != nil {
		t.Fatal(err)
	}
	if got.DSN != "postgres://app:p@ss@db:5432/app" || got.User != "app" || got.Password != "s3cret-from-file" {
		t.Fatalf("%+v", got)
	}
	if n := src.fetches.Load(); n != 1 {
		t.Fatalf("one secret used by two keys is fetched once, got %d fetches", n)
	}
	for _, e := range c.Explain() {
		switch e.Key {
		case "db.dsn", "db.user", "db.password":
			if e.Value != "******" {
				t.Errorf("%s from a secret must be masked: %q", e.Key, e.Value)
			}
			if !strings.Contains(e.Source, "://") {
				t.Errorf("%s: the source names the reference: %q", e.Key, e.Source)
			}
		case "db.pool":
			if e.Value != "4" {
				t.Errorf("an ordinary value is shown: %q", e.Value)
			}
		}
	}
	if refs := c.SecretRefs(); len(refs) != 2 || refs[0] != "file://"+secretFile || refs[1] != "mem://db" {
		t.Fatalf("refs %v", refs)
	}
}

// A secret that cannot be fetched stops the bind; it never falls through to
// a value from a lower layer (here config.yaml's development value).
func TestSecretFailureNeverFallsThrough(t *testing.T) {
	for name, ref := range map[string]string{"unknown scheme": "${nosuch://x}", "missing secret": "${mem://absent}",
		"missing field": "${mem://db#nope}", "not json": "${mem://plain#field}", "missing file": "${file:///does/not/exist}"} {
		t.Run(name, func(t *testing.T) {
			c := loadWith(t, map[string]string{
				"config.yaml":      "db:\n  dsn: sqlite://dev.db\n",
				"config-prod.yaml": "db:\n  dsn: " + ref + "\n",
			})
			c.ConfigureSecrets(SecretSettings{StartupTimeout: time.Millisecond})
			_ = c.SetSecretSource("mem", &fakeSource{values: map[string]string{"db": `{"user":"u"}`, "plain": "x"}})
			_, err := Bind[dbSection](c, "db")
			if err == nil || !strings.Contains(err.Error(), "db.dsn") {
				t.Fatalf("want an error naming the key, got %v", err)
			}
			if strings.Contains(err.Error(), "sqlite") {
				t.Fatalf("the lower layer's value leaked into the error: %v", err)
			}
			if v, _, ok := c.Lookup("db.dsn"); ok {
				t.Fatalf("Lookup must not fall through either: %v", v)
			}
		})
	}
}

func TestPlaceholdersThatAreNotSecrets(t *testing.T) {
	c := loadWith(t, map[string]string{"config-prod.yaml": "a: ${PLAIN}\nb: ${vault:fallback}\nc: $${mem://x}\n"})
	type s struct{ A, B, C string }
	got, err := Bind[s](c, "")
	if err != nil {
		t.Fatal(err)
	}
	if got.A != "from-env" || got.B != "fallback" || got.C != "${mem://x}" {
		t.Fatalf("%+v", got)
	}
}

func TestFirstFetchRetriesTransientErrorsOnly(t *testing.T) {
	c := loadWith(t, map[string]string{"config-prod.yaml": "db:\n  dsn: ${flaky://db}\n"})
	var calls atomic.Int32
	_ = c.SetSecretSource("flaky", SecretSourceFunc(func(context.Context, string) (SecretValue, error) {
		if calls.Add(1) < 3 {
			return SecretValue{}, errors.New("connection reset")
		}
		return SecretValue{Value: "ok"}, nil
	}))
	got, err := Bind[dbSection](c, "db")
	if err != nil || got.DSN != "ok" || calls.Load() != 3 {
		t.Fatalf("%v %+v after %d calls", err, got, calls.Load())
	}

	c = loadWith(t, map[string]string{"config-prod.yaml": "db:\n  dsn: ${denied://db}\n"})
	calls.Store(0)
	_ = c.SetSecretSource("denied", SecretSourceFunc(func(context.Context, string) (SecretValue, error) {
		calls.Add(1)
		return SecretValue{}, &PermanentSecretError{errors.New("access denied")}
	}))
	if _, err := Bind[dbSection](c, "db"); err == nil || calls.Load() != 1 {
		t.Fatalf("a permanent error is not retried: %v after %d calls", err, calls.Load())
	}
}

type keyed struct {
	Key string `validate:"min=8"`
}

func TestRefreshAppliesRotatedSecretsAllOrNothing(t *testing.T) {
	c := loadWith(t, map[string]string{"config-prod.yaml": "app:\n  key: ${mem://key}\n"})
	src := &fakeSource{values: map[string]string{"key": "first-key"}}
	_ = c.SetSecretSource("mem", src)
	d, err := NewDynamic[keyed](c, "app")
	if err != nil {
		t.Fatal(err)
	}
	var rotations []SecretRotation
	c.OnSecretRotation(func(r SecretRotation) { rotations = append(rotations, r) })
	now := time.Now()
	c.secrets().now = func() time.Time { return now }
	ctx := context.Background()

	// Not due yet: nothing is fetched.
	if err := c.RefreshSecrets(ctx); err != nil || src.fetches.Load() != 1 {
		t.Fatalf("%v, %d fetches", err, src.fetches.Load())
	}
	now = now.Add(6 * time.Minute)
	// Due, unchanged: fetched, nothing applied.
	if err := c.RefreshSecrets(ctx); err != nil || len(rotations) != 0 {
		t.Fatalf("%v %v", err, rotations)
	}
	// Rotated: applied, subscribers told, with the grace.
	src.set("key", "second-key")
	now = now.Add(6 * time.Minute)
	if err := c.RefreshSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if d.Get().Key != "second-key" || len(rotations) != 1 || rotations[0].Refs[0] != "mem://key" || rotations[0].Grace != 5*time.Minute {
		t.Fatalf("%+v %+v", d.Get(), rotations)
	}
	// A rotated value that fails validation is rejected: the previous stays.
	src.set("key", "short")
	now = now.Add(6 * time.Minute)
	if err := c.RefreshSecrets(ctx); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("want a rejection, got %v", err)
	}
	if d.Get().Key != "second-key" || len(rotations) != 1 {
		t.Fatalf("%+v %d", d.Get(), len(rotations))
	}
	if v, _ := c.secrets().resolve("mem://key"); v != "second-key" {
		t.Fatalf("the rejected value must not stay in the cache: %q", v)
	}
	// The source failing: the last value is kept, the error reported.
	src.mu.Lock()
	src.fail = errors.New("throttled")
	src.mu.Unlock()
	now = now.Add(6 * time.Minute)
	if err := c.RefreshSecrets(ctx); err == nil || !strings.Contains(err.Error(), "keeping the previous value") {
		t.Fatalf("want the fetch error, got %v", err)
	}
	if d.Get().Key != "second-key" {
		t.Fatal(d.Get())
	}
}

func TestLeasesAreRefreshedBeforeTheyExpire(t *testing.T) {
	c := loadWith(t, map[string]string{"config-prod.yaml": "db:\n  dsn: ${mem://creds}\n"})
	src := &fakeSource{values: map[string]string{"creds": "v1"}, ttl: 30 * time.Second}
	_ = c.SetSecretSource("mem", src)
	now := time.Now()
	c.secrets().now = func() time.Time { return now }
	if _, err := Bind[dbSection](c, "db"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(21 * time.Second) // two thirds of the lease
	if err := c.RefreshSecrets(context.Background()); err != nil || src.fetches.Load() != 2 {
		t.Fatalf("a 30s lease is renewed after 20s, not at the 5m interval: %v, %d fetches", err, src.fetches.Load())
	}
}

func TestSetSecretSourceRejectsBadSchemes(t *testing.T) {
	c := FromMap(nil)
	for _, s := range []string{"", "AWS", "1x", "a b", "a_b"} {
		if err := c.SetSecretSource(s, &fakeSource{}); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
	if err := c.SetSecretSource("aws-sm", nil); err == nil {
		t.Error("nil source accepted")
	}
}
