package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// graft migrate: authoring and checking migration files (no database needed),
// and running them (the application binary does that, see db/tool.go).

const migrateUsage = `graft migrate - database migrations

Usage:
  graft migrate new <name> [--dir migrations] [--timestamp]
        Create the next numbered NNN_<name>.up.sql and .down.sql pair.
  graft migrate lint [--dir migrations] [--strict]
        Check the files without a database: names, pairs, gaps, destructive
        statements. Exits 1 on errors (--strict: on warnings too). Run it in CI.

  graft migrate up [--to V] [--dry-run]
  graft migrate down [N | --to V] [--dry-run] [--yes]
  graft migrate redo [--yes]                 roll back the newest migration and apply it again
  graft migrate status [--json]
  graft migrate check [--strict] [--json]
  graft migrate resolve <V> --applied | --rolled-back [--yes]
  graft migrate accept-schema [--yes]
        Run against the database the application is configured for. They build the
        application and run it in tool mode (nothing is started), so the migration
        files, drivers and configuration are exactly the application's own. Pick the
        configuration with --profile (or GRAFT_PROFILE and the usual environment).
          --pkg P         the application's main package (default ".")
          --bin PATH      run an already built binary instead of go run, which is how
                          a deploy step does it: GRAFT_TOOL="migrate up" ./app
          --datasource N  act on a database declared with db.WithDatasource ("all": every one)
        check exits 1 when migrations are pending, a migration was edited, is missing,
        out of order or dirty, or the schema drifted from what the migrations produced.
        In a prod profile, down, resolve and accept-schema need --yes.
`

func cmdMigrate(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(migrateUsage)
		return nil
	}
	switch args[0] {
	case "new":
		return migrateNew(args[1:])
	case "lint":
		return migrateLint(args[1:])
	case "up", "down", "redo", "status", "check", "resolve", "accept-schema":
		return migrateRun(args)
	}
	return fmt.Errorf("unknown migrate command %q\n\n%s", args[0], migrateUsage)
}

// migrateRun forwards the command to the application: its own flags are taken
// out, everything else is the tool's.
func migrateRun(args []string) error {
	var fwd []string
	pkg, bin, profile := ".", "", ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, val, has := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if !strings.HasPrefix(a, "--") || (key != "pkg" && key != "bin" && key != "profile") {
			fwd = append(fwd, a)
			continue
		}
		if !has {
			if i+1 >= len(args) {
				return fmt.Errorf("flag --%s needs a value", key)
			}
			i++
			val = args[i]
		}
		switch key {
		case "pkg":
			pkg = val
		case "bin":
			bin = val
		case "profile":
			profile = val
		}
	}
	env := []string{"GRAFT_TOOL=migrate " + strings.Join(fwd, " ")}
	if profile != "" {
		env = append(env, "GRAFT_PROFILE="+profile)
	}
	if bin == "" {
		return runApp(pkg, env...)
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return exitError(ee.ExitCode()) // the binary already said what went wrong
		}
		return err
	}
	return nil
}

var (
	migFileName  = regexp.MustCompile(`^(\d+)_([A-Za-z0-9_\-]+)\.(up|down)\.sql$`)
	migBadChars  = regexp.MustCompile(`[^a-z0-9]+`)
	destructive  = regexp.MustCompile(`(?i)\b(drop\s+table|drop\s+column|drop\s+schema|drop\s+database|truncate)\b`)
	directiveRe  = regexp.MustCompile(`(?i)^--\s*graft:(\S+)`)
	knownDirectv = map[string]bool{"no-transaction": true}
)

type migFile struct {
	version int64
	width   int
	name    string
	up      string
	down    string
	hasUp   bool
	hasDown bool
}

// scanMigrations reads dir the way the db module does, but tolerantly: every
// oddity becomes a finding instead of stopping at the first.
func scanMigrations(dir string) (files map[int64]*migFile, findings []migFinding, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	files = map[int64]*migFile{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		sub := migFileName.FindStringSubmatch(e.Name())
		if sub == nil {
			findings = append(findings, migFinding{"error", e.Name(), "must be named <version>_<name>.up.sql or <version>_<name>.down.sql"})
			continue
		}
		v, perr := strconv.ParseInt(sub[1], 10, 64)
		if perr != nil {
			findings = append(findings, migFinding{"error", e.Name(), "the version number is too large"})
			continue
		}
		body, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			return nil, nil, rerr
		}
		f := files[v]
		if f == nil {
			f = &migFile{version: v, width: len(sub[1]), name: sub[2]}
			files[v] = f
		} else if f.name != sub[2] {
			findings = append(findings, migFinding{"error", e.Name(), fmt.Sprintf("version %d already has the name %q", v, f.name)})
		}
		if sub[3] == "up" {
			f.up, f.hasUp = string(body), true
		} else {
			f.down, f.hasDown = string(body), true
		}
	}
	return files, findings, nil
}

type migFinding struct{ level, file, msg string }

func lintMigrations(files map[int64]*migFile, found []migFinding) []migFinding {
	versions := make([]int64, 0, len(files))
	for v := range files {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	widths := map[int]bool{}
	for _, v := range versions {
		f := files[v]
		base := fmt.Sprintf("%0*d_%s", f.width, f.version, f.name)
		widths[f.width] = true
		switch {
		case !f.hasUp:
			found = append(found, migFinding{"error", base + ".down.sql", "has no matching .up.sql"})
			continue
		case strings.TrimSpace(f.up) == "":
			found = append(found, migFinding{"error", base + ".up.sql", "is empty"})
		}
		if !f.hasDown {
			found = append(found, migFinding{"warning", base + ".up.sql", "has no .down.sql: it cannot be reverted"})
		} else if strings.TrimSpace(f.down) == "" {
			found = append(found, migFinding{"warning", base + ".down.sql", "is empty: it cannot revert anything"})
		}
		if m := destructive.FindString(f.up); m != "" {
			found = append(found, migFinding{"warning", base + ".up.sql", fmt.Sprintf("contains %q: data is lost for good, and a running older version may still need it (drop in a later release than the one that stops using it)", strings.ToUpper(m))})
		}
		for _, body := range []string{f.up, f.down} {
			for _, line := range strings.Split(body, "\n") {
				l := strings.TrimSpace(line)
				if l == "" {
					continue
				}
				if !strings.HasPrefix(l, "--") {
					break
				}
				if m := directiveRe.FindStringSubmatch(l); m != nil && !knownDirectv[strings.ToLower(m[1])] {
					found = append(found, migFinding{"error", base, fmt.Sprintf("unknown directive %q (known: no-transaction)", "graft:"+m[1])})
				}
			}
		}
	}
	// sequential numbering: a gap usually means a file was lost in a merge
	if len(versions) > 0 && versions[len(versions)-1] < 1_000_000 {
		for i, v := range versions {
			if want := versions[0] + int64(i); v != want {
				found = append(found, migFinding{"warning", fmt.Sprintf("%d_%s", v, files[v].name), fmt.Sprintf("expected version %d: a gap in the numbering (a migration lost in a merge?)", want)})
				break
			}
		}
	}
	if len(widths) > 1 {
		found = append(found, migFinding{"warning", "", "version numbers have different widths (padded and unpadded): they still sort numerically, but it is confusing"})
	}
	return found
}

func migrateLint(args []string) error {
	pos, flags, err := parseArgs(stripBool(args, "strict"), "dir")
	if err != nil || len(pos) > 0 {
		return fmt.Errorf("usage: graft migrate lint [--dir migrations] [--strict]")
	}
	dir := valueOr(flags["dir"], "migrations")
	files, found, err := scanMigrations(dir)
	if err != nil {
		return err
	}
	found = lintMigrations(files, found)
	errs, warns := 0, 0
	for _, f := range found {
		fmt.Printf("%s: %s: %s\n", f.level, filepath.Join(dir, f.file), f.msg)
		if f.level == "error" {
			errs++
		} else {
			warns++
		}
	}
	fmt.Printf("%d migration(s) in %s: %d error(s), %d warning(s)\n", len(files), dir, errs, warns)
	if errs > 0 || (hasBool(args, "strict") && warns > 0) {
		return exitError(1)
	}
	return nil
}

func migrateNew(args []string) error {
	pos, flags, err := parseArgs(stripBool(args, "timestamp"), "dir")
	if err != nil || len(pos) != 1 {
		return fmt.Errorf("usage: graft migrate new <name> [--dir migrations] [--timestamp]")
	}
	dir := valueOr(flags["dir"], "migrations")
	name := strings.Trim(migBadChars.ReplaceAllString(strings.ToLower(pos[0]), "_"), "_")
	if name == "" {
		return fmt.Errorf("%q has no letters or digits to name a migration with", pos[0])
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files, _, err := scanMigrations(dir)
	if err != nil {
		return err
	}
	version, width := nextVersion(files, hasBool(args, "timestamp"), time.Now().UTC())
	base := fmt.Sprintf("%0*d_%s", width, version, name)
	for _, kind := range []string{"up", "down"} {
		path := filepath.Join(dir, base+"."+kind+".sql")
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%s already exists", path)
		}
		body := fmt.Sprintf("-- %s.%s\n", base, kind)
		if kind == "down" {
			body += "-- Undo the matching .up.sql. Delete this file if the change cannot be reverted.\n"
		} else {
			body += "-- Never edit this file once it has been applied anywhere: add a new migration instead.\n"
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
		fmt.Println("created", path)
	}
	return nil
}

// nextVersion picks the next version: one past the highest (keeping its width),
// or a UTC timestamp when asked or when the project already uses them.
func nextVersion(files map[int64]*migFile, timestamp bool, now time.Time) (version int64, width int) {
	var top int64
	width = 3
	for v, f := range files {
		if v > top {
			top = v
		}
		width = max(width, f.width)
	}
	if timestamp || top >= 1_000_000_000 {
		return mustAtoi(now.Format("20060102150405")), 14
	}
	return top + 1, width
}

func mustAtoi(s string) int64 { v, _ := strconv.ParseInt(s, 10, 64); return v }

func valueOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// stripBool removes the named boolean flag, which parseArgs (value flags only) would mis-read.
func stripBool(args []string, name string) []string {
	var out []string
	for _, a := range args {
		if a != "--"+name {
			out = append(out, a)
		}
	}
	return out
}

func hasBool(args []string, name string) bool {
	for _, a := range args {
		if a == "--"+name {
			return true
		}
	}
	return false
}
