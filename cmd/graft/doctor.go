package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Octophyn/graft"
)

// finding is one doctor check result.
type finding struct{ level, where, msg string }

func cmdDoctor(args []string) error {
	pos, flags, err := parseArgs(args, "fail-on", "profile")
	if err != nil {
		return err
	}
	failOn := flags["fail-on"]
	if failOn == "" {
		failOn = "error"
	}
	pkg := ""
	if len(pos) > 0 {
		pkg = pos[0]
	}
	var env []string
	if p := flags["profile"]; p != "" {
		env = append(env, "GRAFT_PROFILE="+p) // inspect the app as it would run with that profile
	}
	tmp, err := os.MkdirTemp("", "graft-doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	reportFile := filepath.Join(tmp, "report.json")
	docsDir := filepath.Join(tmp, "docs")

	if err := runApp(pkg, append(env, graft.EnvInspect+"="+reportFile)...); err != nil {
		return err
	}
	var rep graft.Report
	data, err := os.ReadFile(reportFile)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		return err
	}
	var desc map[string]any
	if len(rep.Artifacts) > 0 {
		if err := runApp(pkg, append(env, graft.EnvBuildDocs+"="+docsDir)...); err != nil {
			return err
		}
		if desc, err = loadDescriptor(filepath.Join(docsDir, "graft.api.json")); err != nil {
			return err
		}
	}

	printReport(rep, desc)
	findings := checks(rep, desc, time.Now())
	fmt.Println("\nChecks")
	if len(findings) == 0 {
		fmt.Println("  all good")
	}
	counts := map[string]int{}
	for _, f := range findings {
		counts[f.level]++
		fmt.Printf("  %-7s %-28s %s\n", f.level, f.where, f.msg)
	}
	fmt.Printf("\n%d error, %d warning, %d info\n", counts["error"], counts["warning"], counts["info"])
	if !isProdProfile(rep.App.Profile) {
		fmt.Printf("profile is %q: production-only findings are shown as info. Run `graft doctor --profile prod` to see what production would report.\n", rep.App.Profile)
	}
	if (failOn == "error" && counts["error"] > 0) || (failOn == "warning" && counts["error"]+counts["warning"] > 0) {
		return exitError(1)
	}
	return nil
}

func printReport(rep graft.Report, desc map[string]any) {
	fmt.Printf("Application  %s %s  (profile %s)\n", rep.App.Name, rep.App.Version, rep.App.Profile)
	fmt.Printf("Modules      %s\n", strings.Join(rep.Modules, ", "))

	fmt.Printf("\nStartup order (%d lifecycle components; stopped in reverse)\n", len(rep.Startup))
	for i, s := range rep.Startup {
		fmt.Printf("  %2d. %s\n", i+1, s)
	}

	fmt.Printf("\nDependency graph (%d providers)\n", len(rep.Graph))
	for _, g := range rep.Graph {
		typ, deps, _ := strings.Cut(g, ": ")
		if deps == "" {
			deps = "-"
		}
		fmt.Printf("  %-44s <- %s\n", typ, deps)
	}

	if len(rep.Conditions) > 0 {
		fmt.Printf("\nConditions (%d graft.When groups)\n", len(rep.Conditions))
		for _, c := range rep.Conditions {
			state := "skipped"
			if c.Applied {
				state = "applied"
			}
			fmt.Printf("  %-8s module %-16s when %s\n", state, c.Module, c.Condition)
		}
	}

	fmt.Printf("\nConfiguration (%d keys; value, then the source that won)\n", len(rep.Config))
	for _, c := range rep.Config {
		fmt.Printf("  %-34s %-22s %s\n", c.Key, c.Value, c.Source)
	}

	if desc != nil {
		eps := list(desc["endpoints"])
		gen := 0
		for _, e := range eps {
			if boolean(obj(e)["generated"]) {
				gen++
			}
		}
		fmt.Printf("\nAPI (%d endpoints, %d types, %d error codes; %d of %d bind and validate with generated code)\n",
			len(eps), len(obj(desc["types"])), len(list(desc["errors"])), gen, len(eps))
		for _, e := range eps {
			m := obj(e)
			extra := ""
			if !boolean(m["generated"]) {
				extra += " reflective"
			}
			if m["auth"] != nil {
				extra += " auth"
			}
			if m["deprecated"] != nil {
				extra += " deprecated"
			}
			fmt.Printf("  %-6s %-40s %s%s\n", str(m["method"]), str(m["path"]), str(m["name"]), extra)
		}
	}
}

// checks are static production-readiness findings.
func checks(rep graft.Report, desc map[string]any, now time.Time) []finding {
	var out []finding
	add := func(level, where, msg string) { out = append(out, finding{level, where, msg}) }
	prod := rep.App.Profile == "prod" || rep.App.Profile == "production"

	for _, c := range rep.Config {
		if prod && c.Key == "server.docs" && c.Value == "on" {
			add("warning", "config server.docs", "API docs are explicitly enabled in the prod profile")
		}
	}
	backendChecks(rep, add)
	secretFileChecks(rep, add)
	productionChecks(rep, add)
	goToolchainCheck(rep, add)
	if desc == nil {
		sortFindings(out)
		return out
	}
	defaultOpen := false // security.default_access is "public" (or no security module reports it)
	hasSecurity := false
	for _, c := range rep.Config {
		if c.Key == "security.default_access" {
			hasSecurity, defaultOpen = true, c.Value == "public"
		}
	}
	names := map[string]bool{}
	for _, e := range list(desc["endpoints"]) {
		m := obj(e)
		key := endpointKey(m)
		if n := str(m["name"]); n != "" {
			if names[n] {
				add("error", key, "duplicate endpoint name")
			}
			names[n] = true
		} else {
			add("warning", key, "has no Name; docs, diffs and the error catalog identify it by method and path")
		}
		switch str(m["method"]) {
		case "POST", "PUT", "PATCH", "DELETE":
			// With deny-by-default (security.default_access: authenticated) an endpoint
			// that declares nothing already needs a login, so only an open default,
			// or no security module at all, leaves it unprotected.
			if m["auth"] == nil && !boolean(m["public"]) && (defaultOpen || !hasSecurity) {
				add("warning", key, "mutating endpoint declares no Auth and nothing requires a login by default (declare Auth, or Public: true if it is meant to be open)")
			}
		}
		if str(m["summary"]) == "" {
			add("info", key, "has no Summary")
		}
		if dep := obj(m["deprecated"]); dep != nil {
			if s := str(dep["sunset"]); s != "" {
				if t, ok := parseSunset(s); ok {
					switch {
					case now.After(t):
						add("error", key, fmt.Sprintf("deprecated endpoint is past its sunset date %s: remove it", s))
					case now.Add(30 * 24 * time.Hour).After(t):
						add("warning", key, fmt.Sprintf("deprecated endpoint reaches its sunset date %s within 30 days", s))
					}
				}
			}
			if str(dep["replacement"]) == "" {
				add("info", key, "deprecated with no Replacement: callers are not told what to use instead")
			}
		}
		if m["body"] != nil && str(m["method"]) == "GET" {
			add("warning", key, "GET endpoint declares a request body")
		}
	}
	generated, total := 0, 0
	for _, e := range list(desc["endpoints"]) {
		total++
		if boolean(obj(e)["generated"]) {
			generated++
		}
	}
	switch {
	case total > 0 && generated == 0:
		add("info", "codegen", "no endpoint uses generated binders: run `graft generate` (and commit graft_gen.go) for faster request handling and docs from your Go comments")
	case generated < total:
		for _, e := range list(desc["endpoints"]) {
			if m := obj(e); !boolean(m["generated"]) {
				add("info", endpointKey(m), "binds with reflection: its request type is not covered by graft_gen.go (new, or `graft generate` reported a reason)")
			}
		}
	}
	sortFindings(out)
	return out
}

func sortFindings(out []finding) {
	sort.SliceStable(out, func(i, j int) bool {
		order := map[string]int{"error": 0, "warning": 1, "info": 2}
		if order[out[i].level] != order[out[j].level] {
			return order[out[i].level] < order[out[j].level]
		}
		return out[i].where < out[j].where
	})
}

// parseSunset reads a Deprecation.Sunset date in the forms web accepts.
func parseSunset(s string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02", time.RFC3339, http.TimeFormat} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
