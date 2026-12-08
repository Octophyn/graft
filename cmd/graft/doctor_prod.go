package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Octophyn/graft"
)

// productionChecks turns the configuration's convenient-for-development
// defaults into findings (security audit, "Residual risks"). It reads only the
// resolved configuration report, so it needs no running application.
//
// In the prod profile a risky setting is a warning or error. In any other
// profile the same setting is only an info, so a developer is not nagged; run
// `graft doctor --profile prod` to see what production would say.
// minSafeGo is the oldest Go release without a known vulnerability that
// reaches a Graft service: GO-2026-6859 (an HTTP/1 server crash through
// MaxBytesReader, which bounds every request body) is fixed in 1.27.4.
// Raise it with the go directive of the modules when a new one lands.
const minSafeGo = "go1.27.4"

// goToolchainCheck reports an application built with a Go older than
// minSafeGo: an error for production, a warning elsewhere.
func goToolchainCheck(rep graft.Report, add func(level, where, msg string)) {
	if rep.GoVersion == "" || !strings.HasPrefix(rep.GoVersion, "go1.") || !goOlder(rep.GoVersion, minSafeGo) {
		return
	}
	level := "warning"
	if isProdProfile(rep.App.Profile) {
		level = "error"
	}
	add(level, "go "+rep.GoVersion, "built with a Go that has a known vulnerability (GO-2026-6859: a client can crash the HTTP/1 server); build with "+minSafeGo+" or newer")
}

// goOlder reports whether Go release a ("go1.27.3") is older than b.
func goOlder(a, b string) bool {
	pa, pb := goParts(a), goParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

// goParts reads "go1.27.3" (or "go1.27rc1", "go1.27") as {1, 27, 3}; a
// pre-release counts as patch -1.
func goParts(v string) [3]int {
	var out [3]int
	v = strings.TrimPrefix(v, "go")
	if i := strings.IndexAny(v, " +-"); i >= 0 {
		v = v[:i] // "go1.27.3 X:nocoverageredesign", devel suffixes
	}
	for i, f := range strings.SplitN(v, ".", 3) {
		if j := strings.IndexAny(f, "rcbeta"); j >= 0 {
			f = f[:j]
			out[2] = -1
		}
		n, _ := strconv.Atoi(f)
		out[i] = n
	}
	return out
}

func productionChecks(rep graft.Report, add func(level, where, msg string)) {
	prod := isProdProfile(rep.App.Profile)
	cfg := map[string]string{}
	src := map[string]string{}
	for _, c := range rep.Config {
		cfg[c.Key], src[c.Key] = c.Value, c.Source
	}
	has := func(k string) bool { _, ok := cfg[k]; return ok }
	set := func(k string) bool { return has(k) && cfg[k] != "" && src[k] != "unset" }
	// level maps the production severity onto the current profile.
	level := func(l string) string {
		if prod {
			return l
		}
		return "info"
	}
	hint := ""
	if !prod {
		hint = " (a production concern: run with --profile prod)"
	}
	where := func(k string) string { return "config " + k }

	// ---- security
	if cfg["security.default_access"] == "public" {
		add(level("warning"), where("security.default_access"),
			"endpoints without an Auth declaration are open to anyone; the secure default is \"authenticated\""+hint)
	}
	if has("security.jwt.secret") {
		noAuth := !set("security.jwt.secret") && !set("security.jwt.jwks_url") && !set("security.oidc.issuer")
		if noAuth && cfg["security.default_access"] != "public" {
			add("info", "config security.jwt", "no JWT secret, JWKS URL or OIDC issuer is configured: protected endpoints reject every request unless you pass security.WithAuthenticators in code")
		}
		if cfg["security.jwt.allow_any_audience"] == "true" {
			add(level("warning"), where("security.jwt.allow_any_audience"),
				"tokens issued to a different application are accepted; set security.jwt.audience instead"+hint)
		}
		if cfg["security.jwt.allow_insecure_jwks"] == "true" {
			add(level("error"), where("security.jwt.allow_insecure_jwks"), "JWKS keys are fetched without TLS: anyone on the path can forge tokens"+hint)
		}
		if cfg["security.jwt.require_expiry"] == "false" {
			add(level("warning"), where("security.jwt.require_expiry"), "tokens without an expiry are accepted and never stop being valid"+hint)
		}
	}
	if origins := cfg["security.cors.allowed_origins"]; strings.Contains(origins, "*") {
		if cfg["security.cors.allow_credentials"] == "true" {
			add(level("error"), where("security.cors.allowed_origins"), "CORS allows every origin together with credentials: any website can act as a logged-in user"+hint)
		} else {
			add(level("warning"), where("security.cors.allowed_origins"), "CORS allows every origin"+hint)
		}
	}
	if has("security.rate_limit.enabled") && cfg["security.rate_limit.enabled"] == "false" {
		add(level("warning"), where("security.rate_limit.enabled"), "rate limiting is off: nothing slows a client that floods the service (or put a limiting proxy in front and ignore this)"+hint)
	}
	if cfg["security.rate_limit.enabled"] == "true" && cfg["security.rate_limit.trust_proxy_header"] != "true" {
		add("info", where("security.rate_limit.trust_proxy_header"), "behind a load balancer every client shares the proxy's address; set trust_proxy_header and proxy_hops so limits apply per client")
	}

	if cfg["security.session.enabled"] == "true" {
		if cfg["security.session.secure"] == "false" {
			add(level("error"), where("security.session.secure"), "the session cookie is sent over plain HTTP, where it can be read from the network"+hint)
		}
		if cfg["security.session.csrf"] == "false" {
			add(level("warning"), where("security.session.csrf"), "cookie-authenticated POST/PUT/PATCH/DELETE requests are not protected against cross-site request forgery"+hint)
		}
		if cfg["security.session.same_site"] == "none" {
			add(level("warning"), where("security.session.same_site"), "the session cookie is sent on cross-site requests; only the CSRF token protects state-changing calls"+hint)
		}
		add("info", where("security.session.enabled"), "sessions live in this process's memory unless the application passes security.WithSessionStore: they are lost on restart and not shared between replicas")
	}

	// ---- management endpoints
	if has("actuator.token") {
		tokenSet := set("actuator.token")
		sharedListener := cfg["actuator.port"] == "0" || cfg["actuator.port"] == ""
		if !tokenSet && sharedListener {
			add(level("warning"), where("actuator.port"),
				"/metrics and the health details are served on the public application port with no token: set actuator.token, or move them to a private actuator.port"+hint)
		}
		if cfg["actuator.sensitive"] == "on" && !tokenSet {
			add(level("error"), where("actuator.sensitive"), "config, beans, pprof and log-level endpoints are open without a token"+hint)
		}
		if cfg["actuator.devtools"] == "on" {
			add(level("error"), where("actuator.devtools"), "the developer UI is enabled"+hint)
		}
	}

	// ---- server
	if has("server.port") {
		if d, err := time.ParseDuration(cfg["server.shutdown_delay"]); err == nil && d == 0 {
			add("info", where("server.shutdown_delay"), "no shutdown delay: behind a load balancer or Kubernetes, set a few seconds so in-flight traffic drains before the listener closes")
		}
		for _, k := range []string{"server.read_header_timeout", "server.read_timeout", "server.write_timeout", "server.idle_timeout"} {
			if d, err := time.ParseDuration(cfg[k]); err == nil && d == 0 {
				add(level("warning"), where(k), "no timeout: a slow client can hold a connection forever"+hint)
			}
		}
		if d, err := time.ParseDuration(cfg["server.request_timeout"]); err == nil && d == 0 {
			add(level("warning"), where("server.request_timeout"), "no request timeout: a stalled dependency (a database that stops answering) holds requests open until the client gives up"+hint)
		}
		if n, err := strconv.ParseInt(cfg["server.max_body_bytes"], 10, 64); err == nil && n <= 0 {
			add(level("warning"), where("server.max_body_bytes"), "request bodies are unbounded"+hint)
		}
		if cfg["server.max_connections"] == "0" {
			add(level("warning"), where("server.max_connections"), "open connections are unlimited: a flood of connections can exhaust file descriptors and memory (or limit them at the load balancer)"+hint)
		}
		if has("server.hsts.enabled") && cfg["server.hsts.enabled"] != "true" && prod {
			add("info", where("server.hsts.enabled"), "no Strict-Transport-Security header: enable server.hsts when every page is served over HTTPS (or have the proxy add it)")
		}
	}

	// ---- database
	if has("database.driver") {
		if n, err := strconv.Atoi(cfg["database.max_open_conns"]); err == nil && n <= 0 {
			add(level("warning"), where("database.max_open_conns"), "the connection pool is unbounded: a traffic spike can exhaust the database's connections"+hint)
		}
		if cfg["database.migrate"] == "on" {
			add(level("warning"), where("database.migrate"), "every replica migrates at startup (they take a lock, but a bad migration then blocks every rollout); run migrations as a deploy step (graft migrate up, or GRAFT_TOOL=\"migrate up\" ./app) and set \"check\", which refuses to start against a database that is behind or has drifted, or \"off\""+hint)
		}
	}

	// ---- observability
	if has("telemetry.enabled") && cfg["telemetry.enabled"] == "true" {
		if cfg["telemetry.exporter"] == "none" && cfg["telemetry.metrics_exporter"] == "none" {
			add("info", where("telemetry.exporter"), "tracing runs but nothing is exported; set telemetry.exporter: otlp so traces leave the process")
		}
		if cfg["telemetry.sample_ratio"] == "1" && prod {
			add("info", where("telemetry.sample_ratio"), "every trace is recorded (sample_ratio 1); lower it for a high-traffic service to bound cost")
		}
		if cfg["telemetry.exporter"] == "otlp" && cfg["telemetry.insecure"] == "true" {
			add(level("warning"), where("telemetry.insecure"), "spans are sent to the collector without TLS"+hint)
		}
	}
	if cfg["server.access_log"] == "false" && prod {
		add("info", where("server.access_log"), "the access log is off")
	}

	// ---- background work
	if cfg["jobs.scheduler"] == "true" && cfg["jobs.concurrency"] == "0" {
		add("info", where("jobs.concurrency"), "this instance runs the scheduler but processes no jobs")
	}
	if cfg["outbox.require_transaction"] == "false" {
		add(level("warning"), where("outbox.require_transaction"), "events can be published without the database transaction: an event may be sent for data that was rolled back"+hint)
	}
	if v := cfg["jobs.visibility_timeout"]; v != "" {
		if d, err := time.ParseDuration(v); err == nil && d < 10*time.Second && prod {
			add("info", where("jobs.visibility_timeout"), fmt.Sprintf("a %s job lease is short: a paused worker (GC, slow database) can have its job run twice", d))
		}
	}
}

func isProdProfile(p string) bool { return p == "prod" || p == "production" }
