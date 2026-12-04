package config

import (
	"testing"
	"time"
)

func TestExpand(t *testing.T) {
	env := map[string]string{"HOST": "db", "EMPTY": "", "PORT": "5432"}
	look := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"plain", "plain", true},
		{"8080", "8080", true},
		{"${HOST}", "db", true},
		{"${MISSING}", "", false},
		{"${MISSING:20}", "20", true},
		{"${MISSING:cooldefaultval}", "cooldefaultval", true},
		{"${HOST:other}", "db", true},
		{"${EMPTY:other}", "", true}, // set but empty counts as set
		{"${MISSING:}", "", true},
		{"${MISSING:http://x:80}", "http://x:80", true},
		{"postgres://${HOST}:${PORT}/app", "postgres://db:5432/app", true},
		{"a-${HOST}-${MISSING:z}-b", "a-db-z-b", true},
		{"a-${HOST}-${MISSING}", "", false},
		{"$${HOST}", "${HOST}", true},
		{"${bad name}", "${bad name}", true}, // not a placeholder: left alone
		{"${unclosed", "${unclosed", true},
		{"${}", "${}", true},
		{"$HOST", "$HOST", true},
	}
	for _, tc := range cases {
		got, ok, _, _ := expand(tc.in, look, nil)
		if got != tc.want || ok != tc.ok {
			t.Errorf("expand(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPlaceholdersInFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.yaml", "server:\n  port: ${PORT:9000}\n  graceful_shutdown: ${SHUT}\n  mode: ${MODE}\n  token: ${TOKEN}\n  origins: [a]\n  tls:\n    enabled: ${TLS:true}\n    cert: ${CERT}\n")
	write(t, dir, ".env", "CERT=from-dotenv.pem\n")
	env := map[string]string{"TOKEN": "s3cret"}
	load := func() *Config {
		c, err := Load(Options{Dir: dir, LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	c := load()
	s, err := Bind[server](c, "server")
	if err != nil {
		t.Fatal(err)
	}
	if s.Port != 9000 { // env unset, placeholder default used and typed as int
		t.Errorf("port %d", s.Port)
	}
	if s.Shutdown != 30*time.Second { // unresolved, falls to struct default
		t.Errorf("shutdown %v", s.Shutdown)
	}
	if s.Mode != "dev" { // unresolved, falls to struct default
		t.Errorf("mode %q", s.Mode)
	}
	if s.Token != "s3cret" || !s.TLS.Enabled || s.TLS.Cert != "from-dotenv.pem" {
		t.Errorf("%+v", s)
	}
	for _, e := range c.Explain() {
		if e.Key == "server.token" && e.Value != "******" {
			t.Errorf("secret not masked: %q", e.Value)
		}
	}

	// Env is read on every lookup, so a Reload (or later env change) is seen.
	env["PORT"] = "7000"
	if s, _ = Bind[server](load(), "server"); s.Port != 7000 {
		t.Errorf("port after env set: %d", s.Port)
	}
}

func TestPlaceholderRequiredWhenUnresolved(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "config.yaml", "server:\n  tls:\n    cert: ${CERT}\n")
	c, err := Load(Options{Dir: dir, LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Bind[server](c, "server"); err == nil {
		t.Fatal("want a required-validation error, got none")
	}
}

func FuzzExpand(f *testing.F) {
	for _, s := range []string{"", "${A}", "${A:b}", "$${A}", "${", "}", "${:}", "x${A}y${B:c}z", "💥${A:💥}"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _, _, _ = expand(s, func(k string) (string, bool) { return "v", k == "A" }, func(string) (string, error) { return "s", nil })
	})
}
