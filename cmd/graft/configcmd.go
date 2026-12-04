package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const configUsage = `graft config validate [pkg] [--profile p]
graft config show [pkg] [--profile p] [--prefix section] [--json]
graft config explain <key> [pkg] [--profile p]
graft config secrets [--profile p] [--dir d]
  The application's configuration as the given profile (default: the
  application's, prod) binds it, without starting anything. validate exits
  non-zero if any section fails to bind or validate, or a ${VAR} placeholder is
  unresolved; secret references (${awssm://...}, ${vault://...}) are fetched,
  so it needs the identity the application has in that environment. show lists
  every key, its value (secrets masked) and the source that set it; explain
  shows one key. secrets lists the secret references of a profile's files
  without fetching anything (--dir: the configuration directory, default
  $GRAFT_CONFIG_DIR, else config/ if it exists, else .).`

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", configUsage)
	}
	sub, rest := args[0], args[1:]
	if sub == "secrets" {
		return configSecrets(rest)
	}
	asJSON := hasBool(rest, "json")
	rest = stripBool(rest, "json")
	pos, flags, err := parseArgs(rest, "profile", "prefix")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, configUsage)
	}
	var key string
	if sub == "explain" {
		if len(pos) == 0 {
			return fmt.Errorf("graft config explain needs a key, e.g. database.dsn")
		}
		key, pos = pos[0], pos[1:]
	}
	pkg := "."
	if len(pos) > 0 {
		pkg = pos[0]
	}
	switch sub {
	case "validate", "show", "explain":
	default:
		return fmt.Errorf("unknown config command %q\n%s", sub, configUsage)
	}
	rep, _, err := inspectApp(pkg, flags["profile"], false)
	if err != nil {
		return fmt.Errorf("the configuration does not load: %w", err)
	}
	entries := rep.Config
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	switch sub {
	case "validate":
		fmt.Printf("configuration for profile %q is valid (%d keys)\n", rep.App.Profile, len(entries))
		return nil
	case "explain":
		for _, e := range entries {
			if e.Key == key {
				fmt.Printf("%s = %s\n  set by: %s\n  profile: %s\n", e.Key, e.Value, e.Source, rep.App.Profile)
				return nil
			}
		}
		return fmt.Errorf("no key %q in the bound configuration (graft config show lists them)", key)
	}
	prefix := flags["prefix"]
	var shown = entries[:0:0]
	for _, e := range entries {
		if prefix == "" || e.Key == prefix || strings.HasPrefix(e.Key, prefix+".") {
			shown = append(shown, e)
		}
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(shown)
	}
	w := 0
	for _, e := range shown {
		w = max(w, len(e.Key))
	}
	fmt.Printf("profile %s\n", rep.App.Profile)
	for _, e := range shown {
		fmt.Printf("  %-*s  %-30s  %s\n", w, e.Key, e.Value, e.Source)
	}
	return nil
}

// configSecrets lists the secret references in a profile's configuration
// files, read as files: nothing is built or fetched.
func configSecrets(args []string) error {
	pos, flags, err := parseArgs(args, "profile", "dir")
	if err != nil || len(pos) > 0 {
		return fmt.Errorf("usage: graft config secrets [--profile p] [--dir d]")
	}
	profile := flags["profile"]
	if profile == "" {
		profile = "prod"
	}
	dir := flags["dir"]
	if dir == "" {
		dir = os.Getenv("GRAFT_CONFIG_DIR")
	}
	if dir == "" {
		dir = "."
		if st, err := os.Stat("config"); err == nil && st.IsDir() {
			dir = "config"
		}
	}
	type ref struct{ key, file, ref string }
	var refs []ref
	for _, f := range []string{"config.yaml", "config-" + profile + ".yaml"} {
		for key, v := range readFlatYAML(filepath.Join(dir, f)) {
			s, ok := v.(string)
			if !ok {
				continue
			}
			for _, r := range secretRefsIn(s) {
				refs = append(refs, ref{key, f, r})
			}
		}
	}
	if len(refs) == 0 {
		fmt.Printf("no secret references in %s (profile %s)\n", dir, profile)
		return nil
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].key != refs[j].key {
			return refs[i].key < refs[j].key
		}
		return refs[i].file > refs[j].file // the profile's file wins: list it first
	})
	w := 3
	for _, r := range refs {
		w = max(w, len(r.key))
	}
	fmt.Printf("%-*s  %-22s  %s\n", w, "KEY", "FILE", "REFERENCE")
	for _, r := range refs {
		fmt.Printf("%-*s  %-22s  %s\n", w, r.key, r.file, r.ref)
	}
	return nil
}

// secretRefsIn returns the ${scheme://...} references in a value.
func secretRefsIn(s string) []string {
	var out []string
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			return out
		}
		if i > 0 && s[i-1] == '$' { // $${ is an escape
			s = s[i+2:]
			continue
		}
		end := strings.IndexByte(s[i:], '}')
		if end < 0 {
			return out
		}
		body := s[i+2 : i+end]
		if scheme, rest, ok := strings.Cut(body, "://"); ok && rest != "" && scheme != "" && scheme == strings.ToLower(scheme) && !strings.ContainsAny(scheme, " _") {
			out = append(out, body)
		}
		s = s[i+end+1:]
	}
}

const routesUsage = `graft routes [pkg] [--profile dev] [--json]
  Every HTTP endpoint of the application with who may call it (public, any
  login, or the scopes and roles it requires), the typed errors it declares,
  and whether it streams. Built from the API descriptor, without starting,
  with the dev profile's configuration unless --profile says otherwise (the
  routes are the same in every profile; prod needs its secrets to build).`

func cmdRoutes(args []string) error {
	asJSON := hasBool(args, "json")
	pos, flags, err := parseArgs(stripBool(args, "json"), "profile")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, routesUsage)
	}
	pkg := "."
	if len(pos) > 0 {
		pkg = pos[0]
	}
	profile := flags["profile"]
	if profile == "" {
		profile = "dev"
	}
	_, desc, err := inspectApp(pkg, profile, true)
	if err != nil {
		return err
	}
	if desc == nil {
		return fmt.Errorf("this application has no HTTP routes to describe (is web.Module installed?)")
	}
	eps := list(desc["endpoints"])
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(eps)
	}
	type row struct{ method, path, name, access, errors string }
	var rows []row
	for _, e := range eps {
		m := obj(e)
		access := "default"
		switch {
		case boolean(m["public"]):
			access = "public"
		case m["auth"] != nil:
			a := obj(m["auth"])
			var parts []string
			for _, k := range []string{"scopes", "scopes_any", "roles", "roles_any", "sources"} {
				if v := strList(a[k]); len(v) > 0 {
					sep := ","
					if strings.HasSuffix(k, "_any") {
						sep = "|"
					}
					parts = append(parts, strings.TrimSuffix(k, "_any")+"="+strings.Join(v, sep))
				}
			}
			access = "login"
			if len(parts) > 0 {
				access = strings.Join(parts, " ")
			}
		}
		if s := obj(m["stream"]); s != nil {
			access += " [" + str(s["kind"]) + "]"
		}
		rows = append(rows, row{str(m["method"]), str(m["path"]), str(m["name"]), access, strings.Join(strList(m["errors"]), ",")})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].path != rows[j].path {
			return rows[i].path < rows[j].path
		}
		return rows[i].method < rows[j].method
	})
	wp, wn, wa := 4, 4, 6
	for _, r := range rows {
		wp, wn, wa = max(wp, len(r.path)), max(wn, len(r.name)), max(wa, len(r.access))
	}
	fmt.Printf("%-7s %-*s %-*s %-*s %s\n", "METHOD", wp, "PATH", wn, "NAME", wa, "ACCESS", "ERRORS")
	for _, r := range rows {
		fmt.Printf("%-7s %-*s %-*s %-*s %s\n", r.method, wp, r.path, wn, r.name, wa, r.access, r.errors)
	}
	fmt.Printf("\n%d endpoint(s). ACCESS default follows security.default_access (authenticated unless configured otherwise).\n", len(rows))
	return nil
}
