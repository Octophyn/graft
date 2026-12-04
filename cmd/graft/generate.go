package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// genOut and genErr receive the generator's report and warnings (`graft dev`
// redirects them into its own status output).
var (
	genOut io.Writer = os.Stdout
	genErr io.Writer = os.Stderr
)

// cmdGenerate implements `graft generate [dir ...] [--check]`.
//
// For every package under the given directories that uses the web module it
// writes graft_gen.go containing:
//
//   - web.RegisterDocs with the text of your Go doc comments (types and fields),
//     which Graft Docs and the API descriptor use as descriptions;
//   - generated binders and validators for request types, plain Go with no
//     reflection, which web endpoints pick up automatically.
//
// For every package that declares wiring (graft.Provide, ProvideAs...) it also
// emits typed constructor adapters, so the container calls named constructors
// directly instead of through reflection, and it checks the wiring that is
// visible in the source: a dependency on a type the application defines that no
// module provides, and dependency cycles, fail with file:line errors.
//
// A request type or constructor the generator cannot fully translate stays on
// the reflective path (same behaviour, slower) and is reported.
//
// For every application (a main package calling graft.Run) whose configuration
// sets server.docs.enabled, it also builds the API descriptor and the API
// collection, and writes them to graft_docs_gen.go so the running application
// serves them as they are. That runs the application in tool mode (wired, never
// started); --no-docs skips it. --check writes
// nothing and fails if any generated file is missing or stale, for CI.
// --no-wire-check skips the wiring check (for example when generating a single
// package whose providers live in another).
func cmdGenerate(args []string) error {
	var check, noWireCheck, noDocs bool
	var dirs []string
	for _, a := range args {
		switch a {
		case "--check":
			check = true
		case "--no-wire-check":
			noWireCheck = true
		case "--no-docs":
			noDocs = true
		default:
			if strings.HasPrefix(a, "--") {
				return fmt.Errorf("unknown flag %s", a)
			}
			dirs = append(dirs, a)
		}
	}
	if len(dirs) == 0 {
		dirs = []string{"./..."}
	}
	var stale []string
	var total, generatedTypes int

	// Parse everything first: the wiring check needs to see every package.
	var pkgs []*genPkg
	for _, d := range dirs {
		pkgDirs, err := expandDirs(d)
		if err != nil {
			return err
		}
		for _, dir := range pkgDirs {
			importPath, err := importPathFor(dir)
			if err != nil {
				return err
			}
			p, err := parsePackage(dir, importPath)
			if err != nil {
				return err
			}
			if p != nil {
				pkgs = append(pkgs, p)
			}
		}
	}
	g := &wireGraph{pkgs: map[string]*genPkg{}}
	for _, p := range pkgs {
		g.pkgs[p.importPath] = p
	}
	if !noWireCheck {
		errs, warns := g.check(pkgs)
		for _, w := range warns {
			fmt.Fprintf(genErr, "warning: %s\n", w)
		}
		if len(errs) > 0 {
			return fmt.Errorf("wiring errors:\n  %s", strings.Join(errs, "\n  "))
		}
	}
	for _, p := range pkgs {
		dir := p.dir
		res, err := generateFrom(p, g)
		if err != nil {
			return err
		}
		if res.content != nil {
			total++
		}
		generatedTypes += res.requestTypes
		for _, w := range res.warnings {
			fmt.Fprintf(genErr, "warning: %s: %s\n", rel(dir), w)
		}
		target := filepath.Join(dir, genFileName)
		existing, _ := os.ReadFile(target)
		switch {
		case res.content == nil && existing == nil:
		case res.content == nil:
			if check {
				stale = append(stale, rel(target)+" (should be removed)")
			} else if err := os.Remove(target); err != nil {
				return err
			}
		case bytes.Equal(existing, res.content):
		case check:
			stale = append(stale, rel(target))
		default:
			if err := os.WriteFile(target, res.content, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(genOut, "wrote %s (%d request types, %d response encoders, %d documented types, %d typed constructors)\n", rel(target), res.requestTypes, res.responses, res.docTypes, res.constructors)
		}
	}
	if check {
		if len(stale) > 0 {
			sort.Strings(stale)
			return fmt.Errorf("generated files are out of date, run `graft generate`:\n  %s", strings.Join(stale, "\n  "))
		}
		fmt.Fprintln(genOut, "generated files are up to date")
		return nil
	}
	if genDocs && !noDocs {
		buildDocsFor(pkgs)
	}
	fmt.Fprintf(genOut, "%d package(s) processed, %d request type(s) use generated binders\n", total, generatedTypes)
	return nil
}

type genResult struct {
	content      []byte
	warnings     []string
	requestTypes int
	responses    int
	docTypes     int
	constructors int
}

func generateFrom(p *genPkg, g *wireGraph) (*genResult, error) {
	content, err := generate(p, g)
	if err != nil {
		return nil, err
	}
	res := &genResult{content: content, warnings: p.warnings}
	if content != nil {
		res.requestTypes = bytes.Count(content, []byte("web.RegisterCodec("))
		res.responses = bytes.Count(content, []byte("web.RegisterEncoder("))
		res.docTypes = bytes.Count(content, []byte("\": \""))
		res.constructors = bytes.Count(content, []byte("di.RegisterCtor("))
	}
	return res, nil
}

func rel(p string) string {
	wd, _ := os.Getwd()
	if r, err := filepath.Rel(wd, p); err == nil {
		return r
	}
	return p
}

// expandDirs resolves "./..." style patterns into directories containing Go files.
func expandDirs(pattern string) ([]string, error) {
	root, recursive := pattern, false
	if strings.HasSuffix(pattern, "/...") {
		root, recursive = strings.TrimSuffix(pattern, "/..."), true
	}
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	var out []string
	err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if path != abs && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "vendor" || name == "testdata" || name == "node_modules") {
			return fs.SkipDir
		}
		if !recursive && path != abs {
			return fs.SkipDir
		}
		if hasGoFiles(path) {
			out = append(out, path)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

func hasGoFiles(dir string) bool {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") && n != genFileName {
			return true
		}
	}
	return false
}

// importPathFor finds the nearest go.mod above dir and derives the package's
// import path from its module path.
func importPathFor(dir string) (string, error) {
	for cur := dir; ; {
		if data, err := os.ReadFile(filepath.Join(cur, "go.mod")); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "module" {
					rel, err := filepath.Rel(cur, dir)
					if err != nil {
						return "", err
					}
					if rel == "." {
						return strings.Trim(f[1], `"`), nil
					}
					return strings.Trim(f[1], `"`) + "/" + filepath.ToSlash(rel), nil
				}
			}
			return "", fmt.Errorf("%s: go.mod has no module line", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no go.mod found above %s", dir)
		}
		cur = parent
	}
}
