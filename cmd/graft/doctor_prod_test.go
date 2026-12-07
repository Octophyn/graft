package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

func repWith(profile string, kv ...string) graft.Report {
	rep := graft.Report{App: graft.Info{Profile: profile}}
	for i := 0; i < len(kv); i += 2 {
		rep.Config = append(rep.Config, config.Entry{Key: kv[i], Value: kv[i+1], Source: "config.yaml"})
	}
	return rep
}

func prodFindings(rep graft.Report) map[string]string { // where -> level
	out := map[string]string{}
	productionChecks(rep, func(level, where, msg string) { out[where] = level })
	return out
}

func TestProductionChecksAreWarningsInProdAndInfoElsewhere(t *testing.T) {
	kv := []string{"security.default_access", "public", "security.jwt.secret", "******", "security.jwt.allow_any_audience", "true",
		"security.rate_limit.enabled", "false", "actuator.token", "", "actuator.port", "0"}
	prod := prodFindings(repWith("prod", kv...))
	for _, k := range []string{"config security.default_access", "config security.jwt.allow_any_audience", "config security.rate_limit.enabled", "config actuator.port"} {
		if prod[k] != "warning" {
			t.Errorf("%s in prod: %q, want warning (%v)", k, prod[k], prod)
		}
	}
	dev := prodFindings(repWith("dev", kv...))
	for k, l := range dev {
		if l != "info" {
			t.Errorf("%s in dev: %q, want info", k, l)
		}
	}
	if len(dev) == 0 {
		t.Error("dev should still mention them as info")
	}
}

func TestProductionChecksErrors(t *testing.T) {
	got := prodFindings(repWith("prod",
		"security.jwt.secret", "******", "security.jwt.allow_insecure_jwks", "true",
		"security.cors.allowed_origins", "[*]", "security.cors.allow_credentials", "true",
		"actuator.token", "", "actuator.port", "0", "actuator.sensitive", "on", "actuator.devtools", "on"))
	for _, k := range []string{"config security.jwt.allow_insecure_jwks", "config security.cors.allowed_origins", "config actuator.sensitive", "config actuator.devtools"} {
		if got[k] != "error" {
			t.Errorf("%s: %q, want error (%v)", k, got[k], got)
		}
	}
}

func TestProductionChecksWarnOnDisabledRequestTimeout(t *testing.T) {
	got := prodFindings(repWith("prod", "server.port", "8080", "server.request_timeout", "0s"))
	if got["config server.request_timeout"] != "warning" {
		t.Fatalf("want a warning for request_timeout 0, got %v", got)
	}
}

func TestProductionChecksQuietForAHardenedConfig(t *testing.T) {
	rep := repWith("prod",
		"security.default_access", "authenticated", "security.jwt.secret", "******", "security.jwt.require_expiry", "true",
		"security.rate_limit.enabled", "true", "security.rate_limit.trust_proxy_header", "true",
		"actuator.token", "******", "actuator.port", "9090", "actuator.sensitive", "auto", "actuator.devtools", "auto",
		"server.port", "8080", "server.shutdown_delay", "5s", "server.read_header_timeout", "5s", "server.read_timeout", "30s",
		"server.write_timeout", "30s", "server.idle_timeout", "2m", "server.max_body_bytes", "1048576", "server.request_timeout", "30s",
		"database.driver", "pgx", "database.max_open_conns", "20", "database.migrate", "off")
	rep.Config[0].Source, rep.Config[1].Source = "default", "env"
	for i := range rep.Config {
		if rep.Config[i].Key == "actuator.token" {
			rep.Config[i].Source = "env"
		}
	}
	if got := prodFindings(rep); len(got) != 0 {
		t.Fatalf("a hardened configuration must produce no findings: %v", got)
	}
}

func TestMutatingEndpointCheckRespectsDenyByDefault(t *testing.T) {
	desc := map[string]any{"endpoints": []any{map[string]any{"method": "POST", "path": "/x", "name": "x", "summary": "s", "generated": true}}}
	has := func(rep graft.Report) bool {
		for _, f := range checks(rep, desc, time.Now()) {
			if strings.Contains(f.msg, "mutating endpoint declares no Auth") {
				return true
			}
		}
		return false
	}
	if has(repWith("prod", "security.default_access", "authenticated")) {
		t.Error("deny-by-default already protects an undeclared endpoint")
	}
	if !has(repWith("prod", "security.default_access", "public")) {
		t.Error("an open default leaves it unprotected")
	}
	if !has(repWith("prod")) {
		t.Error("with no security module nothing protects it")
	}
}

func TestProductionChecksForSessions(t *testing.T) {
	got := prodFindings(repWith("prod", "security.session.enabled", "true", "security.session.secure", "false",
		"security.session.csrf", "false", "security.session.same_site", "none"))
	if got["config security.session.secure"] != "error" || got["config security.session.csrf"] != "warning" || got["config security.session.same_site"] != "warning" {
		t.Fatalf("%v", got)
	}
	if got["config security.session.enabled"] != "info" {
		t.Fatalf("the in-memory store note: %v", got)
	}
	if quiet := prodFindings(repWith("prod", "security.session.enabled", "false", "security.session.secure", "false")); len(quiet) != 0 {
		t.Fatalf("session settings are irrelevant while sessions are off: %v", quiet)
	}
}

func TestConnectionLimitAndHSTSFindings(t *testing.T) {
	out := map[string]string{}
	rep := graft.Report{App: graft.Info{Profile: "prod"}, Config: []config.Entry{
		{Key: "server.port", Value: "8080"}, {Key: "server.max_connections", Value: "0"}, {Key: "server.hsts.enabled", Value: "false"},
	}}
	productionChecks(rep, func(level, where, msg string) { out[where] = level })
	if out["config server.max_connections"] != "warning" || out["config server.hsts.enabled"] != "info" {
		t.Fatalf("%v", out)
	}
	out = map[string]string{}
	rep.Config[1].Value, rep.Config[2].Value = "10000", "true"
	productionChecks(rep, func(level, where, msg string) { out[where] = level })
	if _, ok := out["config server.max_connections"]; ok {
		t.Fatalf("a limit set: %v", out)
	}
	if _, ok := out["config server.hsts.enabled"]; ok {
		t.Fatalf("HSTS on: %v", out)
	}
}

func TestGoToolchainCheck(t *testing.T) {
	for v, older := range map[string]bool{"go1.27.3": true, "go1.27.0": true, "go1.27rc1": true, "go1.26.9": true,
		"go1.27.4": false, "go1.27.10": false, "go1.28": false, "go1.28rc1": false, "go1.27.4 X:boringcrypto": false} {
		if got := goOlder(v, minSafeGo); got != older {
			t.Errorf("goOlder(%q) = %v", v, got)
		}
	}
	var got []string
	add := func(level, where, msg string) { got = append(got, level+" "+where+" "+msg) }
	goToolchainCheck(graft.Report{GoVersion: "go1.27.3", App: graft.Info{Profile: "prod"}}, add)
	goToolchainCheck(graft.Report{GoVersion: "go1.27.3", App: graft.Info{Profile: "dev"}}, add)
	goToolchainCheck(graft.Report{GoVersion: "go1.27.4", App: graft.Info{Profile: "prod"}}, add)
	goToolchainCheck(graft.Report{}, add) // an application built before the field existed
	if len(got) != 2 || !strings.HasPrefix(got[0], "error go go1.27.3") || !strings.Contains(got[0], "GO-2026-6859") || !strings.HasPrefix(got[1], "warning") {
		t.Fatalf("%q", got)
	}
}
