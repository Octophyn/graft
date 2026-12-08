package main

import (
	"bytes"
	"embed"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"text/template"
)

//go:embed templates/new
var newTemplates embed.FS

var projectName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// latestRelease is the newest Graft release when this CLI was built. A CLI
// installed from a tag (go install .../cmd/graft@v0.1.0) pins new projects to
// its own version instead; this is for development builds, which have none.
// Update it when releasing (Dev/RELEASING.md).
const latestRelease = "v0.2.0"

// graftRelease is the Graft version new projects require: the CLI's own when
// it was installed from a release tag (the generated code it writes is made
// for that runtime), otherwise latestRelease.
func graftRelease() string {
	if bi, ok := debug.ReadBuildInfo(); ok && semverTag.MatchString(bi.Main.Version) {
		return bi.Main.Version
	}
	return latestRelease
}

// semverTag matches a release version, not a pseudo-version or "(devel)".
var semverTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// The third-party modules a new project imports directly, at the versions Graft is
// tested with (a test keeps them equal to e2e/go.mod). Pinned, go mod tidy
// has nothing to look up, and a new project does not start on whatever
// release is newest that day.
const (
	pgxVersion      = "v5.13.0"
	sqliteVersion   = "v1.64.0"
	protobufVersion = "v1.36.12" // the gRPC template's well-known types
)

type projectData struct {
	Name, Module, GoVersion, GoMinor, GraftVersion, Replace, EnvPrefix string
	PgxVersion, SQLiteVersion, ProtobufVersion                         string

	// Template is the template's name; the flags below are what it includes.
	Template string
	Hello    bool // internal/hello: a public endpoint
	Notes    bool // internal/notes: a repository, CRUD endpoints, writes behind an API key
	DB       bool // db.Module with SQLite in development and Postgres in production, migrations/
	GRPC     bool // internal/greeter: a typed gRPC service
	Worker   bool // internal/worker: a durable job on a schedule, an exactly-once consumer

	// ReplaceModules are the module directories ("" for the root) that
	// --replace points at the checkout.
	ReplaceModules []string
}

// projectTemplates are the starting points graft new offers.
var projectTemplates = []struct {
	name, summary string
	set           func(*projectData)
}{
	{"rest", "HTTP API: a public endpoint and notes in a database (SQLite in development, Postgres in production), writes behind an API key",
		func(d *projectData) { d.Hello, d.Notes, d.DB = true, true, true }},
	{"grpc", "gRPC service: a typed service with health and reflection, no database",
		func(d *projectData) { d.GRPC = true }},
	{"worker", "Background worker: a durable job on a schedule and an exactly-once message consumer; health endpoints only",
		func(d *projectData) { d.DB, d.Worker = true, true }},
	{"full", "All of the above in one service",
		func(d *projectData) { d.Hello, d.Notes, d.DB, d.GRPC, d.Worker = true, true, true, true, true }},
}

// publishedModules are the directories of Graft's published modules, for --replace.
var publishedModules = []string{"", "actuator", "cache", "cache/redis", "db", "httpclient", "jobs", "messaging",
	"messaging/kafka", "messaging/nats", "otel", "outbox", "resilience", "resilience/shed", "rpc", "secrets/aws",
	"secrets/azure", "secrets/gcp", "secrets/vault", "security", "security/authserver", "security/oauth2", "security/passwordx", "security/webauthn", "tenancy", "test", "web"}

// wants reports whether the template file rel belongs in the project.
func (d projectData) wants(rel string) bool {
	switch {
	case strings.HasPrefix(rel, "internal/hello/"):
		return d.Hello
	case strings.HasPrefix(rel, "internal/notes/"):
		return d.Notes
	case strings.HasPrefix(rel, "internal/greeter/"):
		return d.GRPC
	case strings.HasPrefix(rel, "internal/worker/"):
		return d.Worker
	case strings.HasPrefix(rel, "migrations/"):
		return d.DB
	}
	return true
}

func printTemplates() {
	fmt.Println("templates (graft new <name> --template <name>):")
	for _, t := range projectTemplates {
		fmt.Printf("  %-7s %s\n", t.name, t.summary)
	}
}

// outputName maps an embedded template path to the generated file path.
var outputName = map[string]string{
	"gitignore.tmpl": ".gitignore",
}

func cmdNew(args []string) error {
	if len(args) == 1 && args[0] == "--list" {
		printTemplates()
		return nil
	}
	pos, flags, err := parseArgs(args, "module", "replace", "template")
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: graft new <name> [--template rest|grpc|worker|full] [--module path] [--replace path-to-graft]; graft new --list")
	}
	name := pos[0]
	if !projectName.MatchString(name) {
		return fmt.Errorf("project name %q must be lowercase letters, digits and dashes, starting with a letter", name)
	}
	dir := name
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("%s already exists", dir)
	}
	goVer := strings.TrimPrefix(runtime.Version(), "go")
	d := projectData{
		Name: name, Module: name, GoVersion: goVer, GoMinor: majorMinor(goVer),
		GraftVersion: graftRelease(), EnvPrefix: strings.ToUpper(strings.ReplaceAll(name, "-", "_")),
		PgxVersion: pgxVersion, SQLiteVersion: sqliteVersion, ProtobufVersion: protobufVersion,
	}
	if m := flags["module"]; m != "" {
		d.Module = m
	}
	d.Template = flags["template"]
	if d.Template == "" {
		d.Template = "rest"
	}
	found := false
	for _, t := range projectTemplates {
		if t.name == d.Template {
			t.set(&d)
			found = true
		}
	}
	if !found {
		printTemplates()
		return fmt.Errorf("unknown template %q", d.Template)
	}
	if r := flags["replace"]; r != "" {
		abs, err := filepath.Abs(r)
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(abs, "go.mod")); err != nil {
			return fmt.Errorf("--replace %s does not look like a Graft checkout (no go.mod)", r)
		}
		d.Replace, d.GraftVersion, d.ReplaceModules = filepath.ToSlash(abs), "v0.0.0", publishedModules
	}
	if err := render(dir, d); err != nil {
		return err
	}
	fmt.Printf("created %s/\n", dir)
	tidy := exec.Command("go", "mod", "tidy")
	tidy.Dir = dir
	tidy.Stderr = os.Stderr
	if err := tidy.Run(); err != nil {
		fmt.Println("warning: go mod tidy failed; run it yourself:", err)
		if d.Replace == "" {
			fmt.Printf("      go.mod requires Graft %s; if the repository is private, set GOPRIVATE=github.com/Octophyn/*\n", d.GraftVersion)
			fmt.Println("      and git credentials, or re-run with --replace <path to your Graft checkout>.")
			return nil
		}
	}
	if abs, err := filepath.Abs(dir); err == nil {
		if err := cmdGenerate([]string{abs + "/...", "--no-docs"}); err != nil { // generated binders + docs from comments
			fmt.Println("warning: graft generate failed:", err)
		}
	}
	fmt.Printf("\nnext:\n  cd %s\n  graft dev                      # run, rebuild on change, dev UI at http://localhost:8080/_graft/\n  open http://localhost:8080/_graft/docs\n", dir)
	return nil
}

func majorMinor(v string) string {
	parts := strings.Split(v, ".")
	if len(parts) >= 2 {
		return parts[0] + "." + parts[1]
	}
	return v
}

func render(dir string, d projectData) error {
	return fs.WalkDir(newTemplates, "templates/new", func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(path, "templates/new/")
		if !d.wants(rel) {
			return nil
		}
		src, err := newTemplates.ReadFile(path)
		if err != nil {
			return err
		}
		t, err := template.New(rel).Parse(string(src))
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		var buf bytes.Buffer
		if err := t.Execute(&buf, d); err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		out := strings.TrimSuffix(rel, ".tmpl")
		if o, ok := outputName[rel]; ok {
			out = o
		}
		body := buf.Bytes()
		if strings.HasSuffix(out, ".go") { // conditional imports and blocks come out formatted
			if body, err = format.Source(body); err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
		}
		target := filepath.Join(dir, filepath.FromSlash(out))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, body, 0o644)
	})
}
