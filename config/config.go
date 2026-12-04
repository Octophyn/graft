// Package config loads layered, strongly-typed configuration.
//
// Precedence, lowest to highest:
//
//	struct-tag defaults < config.yaml < config-{profile}.yaml < .env < environment < CLI flags
//
// Values are bound once at startup into plain structs; nothing here runs on
// the request path.
//
//	type Server struct {
//	    Port            int           `config:"port" default:"8080" validate:"min=1,max=65535"`
//	    GracefulTimeout time.Duration `config:"graceful_shutdown" default:"30s"`
//	}
//	srv, err := config.Bind[Server](cfg, "server")   // env: APP_SERVER_PORT, flag: --server.port
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.yaml.in/yaml/v3"
)

// Options controls loading.
type Options struct {
	Dir       string                      // directory holding config files (default ".")
	Profile   string                      // dev, test, staging, prod, ... (default "prod")
	Args      []string                    // CLI args, parsed for --key=value / --key value
	EnvPrefix string                      // default "APP"
	LookupEnv func(string) (string, bool) // default os.LookupEnv (override in tests)
}

type layer struct {
	name string
	get  func(key string) (any, bool)
}

// Entry describes one bound key, for diagnostics.
type Entry struct {
	Key    string `json:"key"`
	Value  string `json:"value"` // secrets are masked
	Source string `json:"source"`
}

// Config is the loaded configuration. It is safe for concurrent use.
type Config struct {
	profile string
	layers  []layer // highest precedence first

	mu      sync.Mutex
	entries map[string]Entry

	shared *shared // reload state, shared by every config derived from this one
}

// shared is what Override, Defaults and Overlay copies have in common with the
// Config that Load returned: the re-readable files and the Dynamic values.
type shared struct {
	// reload re-reads the files and installs them, returning a function that
	// puts the previous files back; nil for FromMap configs.
	reload func() (rollback func(), err error)
	mu     sync.Mutex
	dyn    []dynamic

	reloading sync.Mutex // one reload (or Refresh) at a time

	hooks    map[int]func() // OnReload subscribers
	nextHook int

	secrets *secretStore // secret sources and fetched values (see SetSecretSource)
}

// dynamic is the reload side of a Dynamic: prepare binds and validates the
// section against the current files, and returns how to install the result.
type dynamic interface {
	prepare() (commit func() []func(), err error)
}

// Load reads files, .env, environment and flags. Missing files are fine;
// unreadable or malformed ones are errors.
func Load(o Options) (*Config, error) {
	if o.Dir == "" {
		o.Dir = "."
	}
	if o.Profile == "" {
		o.Profile = "prod"
	}
	if o.EnvPrefix == "" {
		o.EnvPrefix = "APP"
	}
	if o.LookupEnv == nil {
		o.LookupEnv = os.LookupEnv
	}
	c := &Config{profile: o.Profile, entries: map[string]Entry{}, shared: &shared{}}
	resolveSecret := func(full string) (string, error) { return c.secrets().resolve(full) }

	// The files are held in one atomically swapped snapshot, so Reload changes
	// every file-backed layer at once and readers never see a half-reloaded state.
	type files struct {
		base, prof map[string]any
		dotenv     map[string]string
	}
	readFiles := func() (*files, error) {
		base, err := loadYAML(filepath.Join(o.Dir, "config.yaml"))
		if err != nil {
			return nil, err
		}
		prof, err := loadYAML(filepath.Join(o.Dir, "config-"+o.Profile+".yaml"))
		if err != nil {
			return nil, err
		}
		dotenv, err := loadDotEnv(filepath.Join(o.Dir, ".env"))
		if err != nil {
			return nil, err
		}
		return &files{base, prof, dotenv}, nil
	}
	first, err := readFiles()
	if err != nil {
		return nil, err
	}
	var snap atomic.Pointer[files]
	snap.Store(first)
	c.shared.reload = func() (func(), error) {
		f, err := readFiles()
		if err != nil {
			return nil, err // keep serving the previous snapshot
		}
		old := snap.Swap(f)
		return func() { snap.Store(old) }, nil
	}
	flags := parseFlags(o.Args)

	envName := func(key string) string {
		return o.EnvPrefix + "_" + strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))
	}
	// ${NAME} / ${NAME:default} placeholders in file values read the real
	// environment, then .env, under their literal names (no EnvPrefix).
	placeholderEnv := func(name string) (string, bool) {
		if v, ok := o.LookupEnv(name); ok {
			return v, true
		}
		v, ok := snap.Load().dotenv[name]
		return v, ok
	}
	// expanded resolves placeholders in string values; an unresolvable env
	// placeholder makes the key absent from this layer so lookup falls through,
	// a secret that cannot be fetched is an error (see lookup).
	expanded := func(v any, ok bool) (any, bool) {
		if !ok {
			return nil, false
		}
		if s, isStr := v.(string); isStr {
			r, resolved, refs, err := expand(s, placeholderEnv, resolveSecret)
			if err != nil {
				return secretFailure{err}, true
			}
			if !resolved {
				return nil, false
			}
			if len(refs) > 0 {
				return fromSecret{r, strings.Join(refs, ", ")}, true
			}
			return r, true
		}
		return v, true
	}
	c.layers = []layer{
		{"flag", func(k string) (any, bool) { v, ok := flags[k]; return v, ok }},
		{"env", func(k string) (any, bool) { v, ok := o.LookupEnv(envName(k)); return v, ok }},
		{".env", func(k string) (any, bool) {
			v, ok := snap.Load().dotenv[envName(k)]
			return expanded(v, ok)
		}},
		{"config-" + o.Profile + ".yaml", func(k string) (any, bool) { v, ok := snap.Load().prof[k]; return expanded(v, ok) }},
		{"config.yaml", func(k string) (any, bool) { v, ok := snap.Load().base[k]; return expanded(v, ok) }},
	}
	return c, nil
}

// FromMap builds a Config from literal values (tests, embedded defaults).
func FromMap(values map[string]any) *Config {
	flat := map[string]any{}
	flatten("", values, flat)
	return &Config{
		profile: "test",
		entries: map[string]Entry{},
		layers:  []layer{{"map", func(k string) (any, bool) { v, ok := flat[k]; return v, ok }}},
		shared:  &shared{},
	}
}

// Override returns a copy of c with literal values layered over everything else
// (flags included), labelled source in Explain. Nested maps are flattened to
// dotted keys. It is for tests and embedded settings.
func (c *Config) Override(values map[string]any, source string) *Config {
	flat := map[string]any{}
	flatten("", values, flat)
	layers := append([]layer{{source, func(k string) (any, bool) { v, ok := flat[k]; return v, ok }}}, c.layers...)
	return &Config{profile: c.profile, layers: layers, entries: map[string]Entry{}, shared: c.shared}
}

// Defaults returns a copy of c with literal values as the lowest layer: used
// only for keys no other source sets.
func (c *Config) Defaults(values map[string]any, source string) *Config {
	flat := map[string]any{}
	flatten("", values, flat)
	layers := append(append([]layer{}, c.layers...), layer{source, func(k string) (any, bool) { v, ok := flat[k]; return v, ok }})
	return &Config{profile: c.profile, layers: layers, entries: map[string]Entry{}, shared: c.shared}
}

// Overlay returns a view of c in which every key under base is looked up first
// under over, then under base. Bound to a struct, it gives per-key overrides
// with the base section's defaults, validation and provenance intact:
//
//	tenant := cfg.Overlay("tenants.acme.payments", "payments")
//	pc, err := config.Bind[PaymentsConfig](tenant, "payments") // acme's values over the common ones
//
// Only keys under base are redirected; the rest of the configuration is read
// as usual.
func (c *Config) Overlay(over, base string) *Config {
	over, base = strings.ToLower(strings.Trim(over, ".")), strings.ToLower(strings.Trim(base, "."))
	top := layer{"overlay " + over, func(key string) (any, bool) {
		if key != base && !strings.HasPrefix(key, base+".") {
			return nil, false
		}
		v, src, ok, secret, err := c.lookup(over + strings.TrimPrefix(key, base))
		switch {
		case err != nil:
			return secretFailure{err}, true
		case ok && secret:
			return fromSecret{fmt.Sprint(v), src}, true
		}
		return v, ok
	}}
	return &Config{profile: c.profile, layers: append([]layer{top}, c.layers...), entries: map[string]Entry{}, shared: c.shared}
}

// Profile returns the active profile.
func (c *Config) Profile() string { return c.profile }

// Lookup returns the winning raw value and its source for a dotted key. A
// value whose secret could not be fetched is reported as not found here; Bind
// returns the error.
func (c *Config) Lookup(key string) (value any, source string, ok bool) {
	v, src, found, _, err := c.lookup(key)
	if err != nil {
		return nil, src, false
	}
	return v, src, found
}

// fromSecret is a file value that referenced secrets: the resolved value and
// the references, for the source shown in Explain.
type fromSecret struct{ value, refs string }

// secretFailure is a file value whose secret could not be fetched.
type secretFailure struct{ err error }

// lookup is Lookup with secrets: secret reports a value read from a secret
// (always masked), err a secret that could not be fetched.
func (c *Config) lookup(key string) (value any, source string, ok, secret bool, err error) {
	key = strings.ToLower(key)
	for _, l := range c.layers {
		v, found := l.get(key)
		if !found {
			continue
		}
		switch t := v.(type) {
		case secretFailure:
			return nil, l.name, false, true, fmt.Errorf("%s (from %s): %w", key, l.name, t.err)
		case fromSecret:
			return t.value, l.name + " (" + t.refs + ")", true, true, nil
		}
		return v, l.name, true, false, nil
	}
	return nil, "", false, false, nil
}

// Explain lists every key bound so far with its final value and source.
func (c *Config) Explain() []Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Entry, 0, len(c.entries))
	for _, e := range c.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (c *Config) record(e Entry) {
	c.mu.Lock()
	c.entries[e.Key] = e
	c.mu.Unlock()
}

func loadYAML(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var tree map[string]any
	if err := yaml.Unmarshal(data, &tree); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	flat := map[string]any{}
	flatten("", tree, flat)
	return flat, nil
}

// flatten turns nested maps into dotted lowercase keys. Lists stay as values.
func flatten(prefix string, in map[string]any, out map[string]any) {
	for k, v := range in {
		key := strings.ToLower(k)
		if prefix != "" {
			key = prefix + "." + key
		}
		switch t := v.(type) {
		case map[string]any:
			flatten(key, t, out)
		case map[any]any:
			m := make(map[string]any, len(t))
			for kk, vv := range t {
				m[fmt.Sprint(kk)] = vv
			}
			flatten(key, m, out)
		default:
			out[key] = v
		}
	}
}

func loadDotEnv(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	out := map[string]string{}
	for n, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("config: %s:%d: expected KEY=VALUE", path, n+1)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

// parseFlags understands --a.b=c and --a.b c (and a bare --flag as "true").
func parseFlags(args []string) map[string]any {
	out := map[string]any{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") || len(a) == 2 {
			continue
		}
		// Only the key is case-insensitive; values (paths, secrets) keep their case.
		if k, v, ok := strings.Cut(a[2:], "="); ok {
			out[strings.ToLower(k)] = v
			continue
		}
		key := strings.ToLower(a[2:])
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
			out[key] = args[i+1]
			i++
		} else {
			out[key] = "true"
		}
	}
	return out
}
