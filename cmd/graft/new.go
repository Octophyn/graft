package main

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"text/template"
)

//go:embed templates/new
var newTemplates embed.FS

var projectName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

type projectData struct {
	Name, Module, GoVersion, GoMinor, GraftVersion, Replace, EnvPrefix string
}

// outputName maps an embedded template path to the generated file path.
var outputName = map[string]string{
	"gitignore.tmpl": ".gitignore",
}

func cmdNew(args []string) error {
	pos, flags, err := parseArgs(args, "module", "replace")
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("usage: graft new <name> [--module path] [--replace path-to-graft]")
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
		GraftVersion: "v0.0.2", EnvPrefix: strings.ToUpper(strings.ReplaceAll(name, "-", "_")),
	}
	if m := flags["module"]; m != "" {
		d.Module = m
	}
	if r := flags["replace"]; r != "" {
		abs, err := filepath.Abs(r)
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(abs, "go.mod")); err != nil {
			return fmt.Errorf("--replace %s does not look like a Graft checkout (no go.mod)", r)
		}
		d.Replace, d.GraftVersion = filepath.ToSlash(abs), "v0.0.0"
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
		if err := cmdGenerate([]string{abs + "/..."}); err != nil { // generated binders + docs from comments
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
		target := filepath.Join(dir, filepath.FromSlash(out))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, buf.Bytes(), 0o644)
	})
}
