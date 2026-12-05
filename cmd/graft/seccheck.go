package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Octophyn/graft"
	"go.yaml.in/yaml/v3"
)

const securityUsage = `graft security check [pkg] [--profile prod] [--offline] [--fail-on error|warning|none]
  The security part of graft doctor, plus what only matters for security:
  authentication defaults, CORS, cookies and CSRF, rate limiting, open
  management endpoints, API docs published without a login, endpoints that
  change state without authentication, secrets written into configuration
  files, and (unless --offline) govulncheck. Default profile prod; exits 1 on
  errors (--fail-on warning to include warnings).`

// securityKeys are the configuration findings of graft doctor that concern security.
var securityKeys = []string{"security.", "actuator.", "server.docs", "server.read_header_timeout", "server.read_timeout",
	"server.write_timeout", "server.idle_timeout", "server.request_timeout", "server.max_body_bytes", "server.max_connections", "server.hsts", "telemetry.insecure"}

func cmdSecurity(args []string) error {
	if len(args) == 0 || args[0] != "check" {
		return fmt.Errorf("usage: %s", securityUsage)
	}
	offline := hasBool(args[1:], "offline")
	pos, flags, err := parseArgs(stripBool(args[1:], "offline"), "profile", "fail-on")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", securityUsage)
	}
	pkg := "."
	if len(pos) == 1 {
		pkg = pos[0]
	}
	profile, failOn := flags["profile"], flags["fail-on"]
	if profile == "" {
		profile = "prod"
	}
	if failOn == "" {
		failOn = "error"
	}
	rep, desc, err := inspectApp(pkg, profile, true)
	if err != nil {
		return err
	}
	findings := securityFindings(rep, desc)
	counts := map[string]int{}
	for _, f := range findings {
		counts[f.level]++
		fmt.Printf("  %-7s %-34s %s\n", f.level, f.where, f.msg)
	}
	if len(findings) == 0 {
		fmt.Println("  no configuration or endpoint findings")
	}
	fmt.Printf("\n%d error, %d warning, %d info (profile %s)\n", counts["error"], counts["warning"], counts["info"], rep.App.Profile)
	failed := (failOn == "error" && counts["error"] > 0) || (failOn == "warning" && counts["error"]+counts["warning"] > 0)
	if !offline {
		fmt.Println("\nKnown vulnerabilities (govulncheck)")
		if err := cmdVuln(nil); err != nil {
			fmt.Fprintln(os.Stderr, "graft:", err)
			failed = true
		}
	}
	if failed {
		return exitError(1)
	}
	return nil
}

func securityFindings(rep graft.Report, desc map[string]any) []finding {
	var out []finding
	for _, f := range checks(rep, desc, time.Now()) {
		k := strings.TrimPrefix(f.where, "config ")
		relevant := strings.Contains(f.msg, "declares no Auth") || strings.Contains(f.msg, "the secret is written")
		for _, p := range securityKeys {
			relevant = relevant || (k != f.where && strings.HasPrefix(k, p))
		}
		if relevant {
			out = append(out, f)
		}
	}
	prod := isProdProfile(rep.App.Profile)
	level := func(l string) string {
		if prod {
			return l
		}
		return "info"
	}
	cfg := map[string]string{}
	for _, c := range rep.Config {
		cfg[c.Key] = c.Value
	}
	if cfg["server.docs.enabled"] == "true" && cfg["server.docs.secure.enabled"] != "true" {
		out = append(out, finding{level("warning"), "config server.docs.secure.enabled", "the API docs (every endpoint, its parameters and errors) are served without a login"})
		if cfg["server.docs.try_it"] == "true" {
			out = append(out, finding{level("warning"), "config server.docs.try_it", "the docs page can send requests to this application"})
		}
	}
	sortFindings(out)
	return out
}

// secretFileChecks finds secrets written into a configuration file. The
// report masks secrets, so it reads the file that set each one to tell a value
// from a ${VAR} reference (which is how a secret should come in). A value
// in the prod profile's files is an error: the files are committed and
// shipped in the image.
func secretFileChecks(rep graft.Report, add func(level, where, msg string)) {
	if !isProdProfile(rep.App.Profile) {
		return
	}
	dir := rep.ConfigDir // relative to the working directory the application ran in
	if dir == "" {
		dir = "."
	}
	files := map[string]map[string]any{}
	for _, c := range rep.Config {
		if c.Value != "******" || !strings.HasSuffix(c.Source, ".yaml") || strings.ContainsAny(c.Source, " /\\") {
			continue
		}
		vals, ok := files[c.Source]
		if !ok {
			vals = readFlatYAML(filepath.Join(dir, c.Source))
			files[c.Source] = vals
		}
		raw, found := vals[c.Key]
		if s, isStr := raw.(string); found && (!isStr || (s != "" && !strings.Contains(s, "${"))) {
			add("error", "config "+c.Key, fmt.Sprintf("the secret is written in %s: anyone who can read the repository or the image has it; use ${ENV_VAR} or a secret store", c.Source))
		}
	}
}

// readFlatYAML reads a configuration file into dotted lowercase keys, as the
// config package does; a missing or broken file reads as empty.
func readFlatYAML(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var tree map[string]any
	if yaml.Unmarshal(data, &tree) != nil {
		return nil
	}
	out := map[string]any{}
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			key := strings.ToLower(k)
			if prefix != "" {
				key = prefix + "." + key
			}
			if sub, ok := v.(map[string]any); ok {
				walk(key, sub)
				continue
			}
			out[key] = v
		}
	}
	walk("", tree)
	return out
}
