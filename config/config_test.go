package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type server struct {
	Port     int           `config:"port" default:"8080" validate:"min=1,max=65535"`
	Shutdown time.Duration `config:"graceful_shutdown" default:"30s"`
	Mode     string        `default:"dev" validate:"oneof=dev prod"`
	Origins  []string
	Token    string `secret:"true"`
	TLS      struct {
		Enabled bool
		Cert    string `validate:"required"`
	}
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrecedenceAndProvenance(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.yaml", "server:\n  port: 1000\n  graceful_shutdown: 5s\n  origins: [a, b]\n  tls:\n    cert: c.pem\n")
	write(t, dir, "config-prod.yaml", "server:\n  port: 2000\n  mode: prod\n")
	write(t, dir, ".env", "APP_SERVER_PORT=3000\nAPP_SERVER_TOKEN='s3cret'\n")
	env := map[string]string{"APP_SERVER_PORT": "4000"}
	c, err := Load(Options{
		Dir: dir, Profile: "prod",
		Args:      []string{"--server.shutdown_x", "1", "--server.graceful_shutdown=9s"},
		LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Bind[server](c, "server")
	if err != nil {
		t.Fatal(err)
	}
	if s.Port != 4000 { // env beats .env, profile and base
		t.Fatalf("port %d", s.Port)
	}
	if s.Shutdown != 9*time.Second { // flag beats base yaml
		t.Fatalf("shutdown %v", s.Shutdown)
	}
	if s.Mode != "prod" || s.Token != "s3cret" || len(s.Origins) != 2 || s.TLS.Cert != "c.pem" {
		t.Fatalf("%+v", s)
	}
	got := map[string]Entry{}
	for _, e := range c.Explain() {
		got[e.Key] = e
	}
	if got["server.port"].Source != "env" || got["server.token"].Value != "******" ||
		got["server.mode"].Source != "config-prod.yaml" {
		t.Fatalf("%+v", got)
	}
}

func TestDefaultsAndMissingFiles(t *testing.T) {
	c, err := Load(Options{Dir: t.TempDir(), LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Port int `default:"8080"`
	}
	if err := c.Bind("server", &s); err != nil || s.Port != 8080 {
		t.Fatalf("%v %+v", err, s)
	}
}

func TestValidationReportsEverything(t *testing.T) {
	c := FromMap(map[string]any{"server": map[string]any{"port": 99999, "mode": "weird", "graceful_shutdown": "soon"}})
	_, err := Bind[server](c, "server")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"server.port: must be at most 65535", "server.mode: must be one of", "invalid duration", "server.tls.cert: is required"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

type crossField struct {
	Min int
	Max int
}

func (c crossField) Validate() error {
	if c.Min > c.Max {
		return os.ErrInvalid
	}
	return nil
}

func TestValidatorInterface(t *testing.T) {
	c := FromMap(map[string]any{"r": map[string]any{"min": 5, "max": 1}})
	if _, err := Bind[crossField](c, "r"); err == nil {
		t.Fatal("want cross-field error")
	}
}

func TestSnake(t *testing.T) {
	for in, want := range map[string]string{"GracefulShutdown": "graceful_shutdown", "HTTPPort": "http_port", "Port": "port", "MaxDBConns": "max_db_conns"} {
		if got := snake(in); got != want {
			t.Errorf("%s: %s != %s", in, got, want)
		}
	}
}

func TestStringSliceFromGoValuesAndYAML(t *testing.T) {
	type s struct{ Origins []string }
	for name, raw := range map[string]any{"[]string": []string{"a", "b"}, "[]any (yaml)": []any{"a", "b"}, "csv": "a, b"} {
		c := FromMap(map[string]any{"x": map[string]any{"origins": raw}})
		got, err := Bind[s](c, "x")
		if err != nil || strings.Join(got.Origins, "|") != "a|b" {
			t.Errorf("%s: %v %v", name, got.Origins, err)
		}
	}
}

func TestFlagValuesKeepTheirCase(t *testing.T) {
	c, err := Load(Options{Dir: t.TempDir(), LookupEnv: func(string) (string, bool) { return "", false },
		Args: []string{"--Server.Name=MixedCase-Value", "--server.path", "/Tmp/TestDir/x.db", "--server.flag"}})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"server.name": "MixedCase-Value", "server.path": "/Tmp/TestDir/x.db", "server.flag": "true"} {
		if v, _, ok := c.Lookup(key); !ok || v != want {
			t.Errorf("%s = %v, want %q: flag keys are case-insensitive but values must be preserved", key, v, want)
		}
	}
}

func TestOverrideAndDefaultsLayers(t *testing.T) {
	base := FromMap(map[string]any{"a": map[string]any{"x": "file", "y": "file"}})
	c := base.Override(map[string]any{"a": map[string]any{"x": "forced"}}, "forced").
		Defaults(map[string]any{"a": map[string]any{"x": "default", "z": "default"}}, "defaults")
	for key, want := range map[string][2]string{
		"a.x": {"forced", "forced"},    // an override beats the file
		"a.y": {"file", "map"},         // untouched keys keep their source
		"a.z": {"default", "defaults"}, // a default fills only what nobody set
	} {
		v, src, ok := c.Lookup(key)
		if !ok || v != want[0] || src != want[1] {
			t.Errorf("%s = %v from %q, want %q from %q", key, v, src, want[0], want[1])
		}
	}
	if _, _, ok := base.Lookup("a.z"); ok {
		t.Fatal("the original config must not change")
	}
}

type overlaySettings struct {
	Currency string `default:"USD"`
	Limit    int    `default:"10" validate:"min=1,max=100"`
	Enabled  bool
}

func TestOverlayGivesPerKeyOverridesWithDefaultsAndValidation(t *testing.T) {
	base := FromMap(map[string]any{
		"payments": map[string]any{"currency": "EUR", "enabled": true},
		"tenants":  map[string]any{"acme": map[string]any{"payments": map[string]any{"limit": 50}}, "bad": map[string]any{"payments": map[string]any{"limit": 500}}},
	})
	common, err := Bind[overlaySettings](base, "payments")
	if err != nil || common.Currency != "EUR" || common.Limit != 10 || !common.Enabled {
		t.Fatalf("%+v %v", common, err)
	}
	acme, err := Bind[overlaySettings](base.Overlay("tenants.acme.payments", "payments"), "payments")
	if err != nil || acme.Currency != "EUR" || acme.Limit != 50 || !acme.Enabled {
		t.Fatalf("an override changes only the keys it names: %+v %v", acme, err)
	}
	if _, err := Bind[overlaySettings](base.Overlay("tenants.bad.payments", "payments"), "payments"); err == nil || !strings.Contains(err.Error(), "payments.limit") {
		t.Fatalf("overridden values are validated like any: %v", err)
	}
	unknown, err := Bind[overlaySettings](base.Overlay("tenants.nobody.payments", "payments"), "payments")
	if err != nil || unknown != common {
		t.Fatalf("a tenant with no overrides sees the common settings: %+v %v", unknown, err)
	}
	// keys outside the base section are untouched
	view := base.Overlay("tenants.acme.payments", "payments")
	if v, _, ok := view.Lookup("tenants.acme.payments.limit"); !ok || v != 50 {
		t.Fatal("other keys read normally")
	}
	if _, src, _ := view.Lookup("payments.limit"); !strings.Contains(src, "overlay tenants.acme.payments") {
		t.Fatalf("provenance says it came from the tenant: %q", src)
	}
}

type secretsCfg struct {
	Secret string        `secret:"true" validate:"min=32"`
	Token  string        `secret:"true" validate:"oneof=aaa bbb"`
	Port   int           `secret:"true"`
	Wait   time.Duration `secret:"true"`
	Open   string        `validate:"oneof=aaa bbb"`
}

func TestSecretValuesNeverAppearInErrorsOrProvenance(t *testing.T) {
	c := FromMap(map[string]any{"s": map[string]any{"secret": "hunter2-short", "token": "supersecretvalue",
		"port": "not-a-number-9f3a", "wait": "soon-7c1e", "open": "visible-value"}})
	_, err := Bind[secretsCfg](c, "s")
	if err == nil {
		t.Fatal("expected errors")
	}
	msg := err.Error()
	for _, leak := range []string{"hunter2-short", "supersecretvalue", "not-a-number-9f3a", "soon-7c1e"} {
		if strings.Contains(msg, leak) {
			t.Errorf("a secret value %q appears in the error:\n%s", leak, msg)
		}
	}
	for _, key := range []string{"s.secret", "s.token", "s.port", "s.wait"} {
		if !strings.Contains(msg, key) {
			t.Errorf("the error still names the key %s:\n%s", key, msg)
		}
	}
	if !strings.Contains(msg, `got "visible-value"`) {
		t.Errorf("non-secret values are still quoted, which is what makes the message useful:\n%s", msg)
	}
	for _, e := range c.Explain() {
		if (e.Key == "s.secret" || e.Key == "s.token") && e.Value != "******" {
			t.Errorf("%s shown in Explain: %q", e.Key, e.Value)
		}
	}
}
