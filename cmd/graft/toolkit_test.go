package main

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

func TestPasswordHashRoundTrip(t *testing.T) {
	h, err := hashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	// security.DefaultHasher's format: 600,000 iterations, 16-byte salt, 32-byte key.
	parts := strings.Split(h, "$")
	if len(parts) != 5 || parts[1] != "pbkdf2-sha256" || parts[2] != "i=600000" {
		t.Fatalf("format: %q", h)
	}
	if salt, _ := base64.RawStdEncoding.DecodeString(parts[3]); len(salt) != 16 {
		t.Fatalf("salt length %d", len(salt))
	}
	if key, _ := base64.RawStdEncoding.DecodeString(parts[4]); len(key) != sha256.Size {
		t.Fatalf("key length %d", len(key))
	}
	if ok, err := verifyPassword("correct horse battery", h); !ok || err != nil {
		t.Fatal("the right password does not verify", err)
	}
	if ok, _ := verifyPassword("wrong horse battery", h); ok {
		t.Fatal("a wrong password verifies")
	}
	if _, err := verifyPassword("x", "$2a$10$abc"); err == nil {
		t.Fatal("a bcrypt hash should be refused")
	}
}

func TestNewSecret(t *testing.T) {
	for format, n := range map[string]int{"": 43, "base64url": 43, "base64": 44, "hex": 64} {
		s, err := newSecret(32, format)
		if err != nil || len(s) != n {
			t.Errorf("%q: %q (%v), want length %d", format, s, err, n)
		}
	}
	a, _ := newSecret(32, "")
	b, _ := newSecret(32, "")
	if a == b {
		t.Error("two secrets are equal")
	}
	if _, err := newSecret(32, "rot13"); err == nil {
		t.Error("unknown format accepted")
	}
}

func TestSecretFileChecks(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte("security:\n  jwt:\n    secret: literal-value\ndatabase:\n  dsn: ${SHOP_DATABASE_DSN}\nactuator:\n  token: \"\"\n"), 0o644)
	rep := graft.Report{App: graft.Info{Profile: "prod"}, ConfigDir: dir, Config: []config.Entry{
		{Key: "security.jwt.secret", Value: "******", Source: "config-prod.yaml"},
		{Key: "database.dsn", Value: "******", Source: "config-prod.yaml"},
		{Key: "actuator.token", Value: "******", Source: "config-prod.yaml"},
		{Key: "cache.redis.password", Value: "******", Source: "env"},
	}}
	var got []string
	add := func(level, where, msg string) { got = append(got, level+" "+where) }
	secretFileChecks(rep, add)
	if len(got) != 1 || got[0] != "error config security.jwt.secret" {
		t.Fatalf("want only the literal secret, got %v", got)
	}
	got = nil
	rep.App.Profile = "dev"
	if secretFileChecks(rep, add); len(got) != 0 {
		t.Fatalf("dev profile: %v", got)
	}
	// security check keeps it, and the docs findings.
	rep.App.Profile = "prod"
	rep.Config = append(rep.Config, config.Entry{Key: "server.docs.enabled", Value: "true", Source: "config.yaml"},
		config.Entry{Key: "cache.driver", Value: "memory", Source: "default"})
	fs := securityFindings(rep, nil)
	var wheres []string
	for _, f := range fs {
		wheres = append(wheres, f.level+" "+f.where)
	}
	want := "error config security.jwt.secret|warning config server.docs.secure.enabled"
	if strings.Join(wheres, "|") != want {
		t.Fatalf("security findings %v, want %s", wheres, want)
	}
}

func TestCompletionCoversEveryCommand(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "case \"") {
			continue
		}
		for _, c := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(line, "case "), ":"), ",") {
			c = strings.Trim(strings.TrimSpace(c), `"`)
			if strings.HasPrefix(c, "-") || c == "--version" {
				continue
			}
			if _, ok := commandTree[c]; !ok {
				t.Errorf("command %q is missing from commandTree (completion)", c)
			}
		}
	}
	for _, sh := range []string{"bash", "zsh", "fish"} {
		s, err := completionScript(sh)
		if err != nil || !strings.Contains(s, "migrate") || !strings.Contains(s, "accept-schema") {
			t.Errorf("%s: %v\n%s", sh, err, s)
		}
	}
}

func TestParseAndCompareBench(t *testing.T) {
	base := []byte("goos: linux\npkg: example.com/a\nBenchmarkX-8   100  200 ns/op  64 B/op  2 allocs/op\nBenchmarkX-8   100  220 ns/op  64 B/op  2 allocs/op\nBenchmarkX-8   100  210 ns/op  64 B/op  2 allocs/op\nBenchmarkY-8 10 1000 ns/op 0 B/op 0 allocs/op\nPASS\n")
	cur := []byte("pkg: example.com/a\nBenchmarkX-16  100  212 ns/op  64 B/op  2 allocs/op\nBenchmarkY-16 10 1000 ns/op 8 B/op 1 allocs/op\nBenchmarkZ-16 10 5 ns/op\n")
	b, c := parseBench(base), parseBench(cur)
	if r := b["example.com/a.BenchmarkX"]; r.ns != 210 || r.allocs != 2 {
		t.Fatalf("median: %+v (%v)", r, b)
	}
	var out bytes.Buffer
	if n := compareBench(&out, b, c, 10); n != 1 { // Y allocates more; X is within 10%
		t.Fatalf("regressions %d\n%s", n, out.String())
	}
	if !strings.Contains(out.String(), "BenchmarkZ") || !strings.Contains(out.String(), "new") {
		t.Fatalf("new benchmark not listed:\n%s", out.String())
	}
}

func TestClassifyLicense(t *testing.T) {
	root, _ := os.ReadFile("../../LICENSE")
	cases := map[string]string{
		string(root): "Apache-2.0",
		"MIT License\n\nPermission is hereby granted, free of charge, to any person":                                     "MIT",
		"Redistribution and use in source and binary forms, with or without\nmodification... Neither the name of Google": "BSD-3-Clause",
		"Redistribution and use in source and binary forms, with or without modification":                                "BSD-2-Clause",
		"GNU AFFERO GENERAL PUBLIC LICENSE Version 3":                                                                    "AGPL-3.0",
		"GNU GENERAL PUBLIC LICENSE\n Version 2, June 1991":                                                              "GPL-2.0",
		"Mozilla Public License Version 2.0":                                                                             "MPL-2.0",
		"some custom terms":                                                                                              "UNKNOWN",
	}
	for text, want := range cases {
		if got := classifyLicense(text); got != want {
			t.Errorf("%.40q: %s, want %s", text, got, want)
		}
	}
}

// Every published module carries the repository's LICENSE: a module zip holds
// only its own directory, and pkg.go.dev and license scanners read it there.
func TestPublishedModulesCarryLicense(t *testing.T) {
	work, err := os.ReadFile("../../go.work")
	if err != nil {
		t.Skip("not in the workspace")
	}
	root, _ := os.ReadFile("../../LICENSE")
	for _, line := range strings.Split(string(work), "\n") {
		dir := strings.TrimSpace(line)
		if !strings.HasPrefix(dir, "./") {
			continue
		}
		switch dir {
		case "./bench", "./e2e", "./integration":
			continue
		}
		got, err := os.ReadFile(filepath.Join("../..", dir, "LICENSE"))
		if err != nil || !bytes.Equal(got, root) {
			t.Errorf("%s/LICENSE is missing or differs from the root LICENSE (copy it)", dir)
		}
	}
}

func TestSBOMFromBuildInfo(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	bi, err := buildinfo.ReadFile(exe)
	if err != nil {
		t.Skip(err)
	}
	doc, err := sbomFor(bi)
	if err != nil {
		t.Fatal(err)
	}
	if doc["bomFormat"] != "CycloneDX" || doc["specVersion"] != "1.5" {
		t.Fatalf("%v", doc)
	}
	comps := doc["components"].([]cdxComponent)
	found := false
	for _, c := range comps {
		if strings.HasPrefix(c.PURL, "pkg:golang/go.yaml.in/yaml/v3@") {
			found = len(c.Hashes) == 1 && len(c.Hashes[0].Content) == 64
		}
	}
	if !found {
		t.Fatalf("the YAML dependency (with its hash) is not in the SBOM: %+v", comps)
	}
}

func TestSecretRefsIn(t *testing.T) {
	got := secretRefsIn("postgres://${USER}:${awssm://prod/db#password}@h/${vault://kv/x?version=2}$${gcpsm://escaped}${file:///run/s}")
	want := []string{"awssm://prod/db#password", "vault://kv/x?version=2", "file:///run/s"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q", got)
	}
}
