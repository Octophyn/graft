package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestTemplatesBuildAndPass renders every template against this checkout
// (--replace) and runs go build, go vet and go test -race in the result, so a
// template cannot drift from the framework's API. It downloads the templates'
// third-party modules, so it runs when asked: GRAFT_TEMPLATE_TEST=1
// (make template-check, part of make ci).
func TestTemplatesBuildAndPass(t *testing.T) {
	if os.Getenv("GRAFT_TEMPLATE_TEST") != "1" {
		t.Skip("set GRAFT_TEMPLATE_TEST=1 to build and test every graft new template (make template-check)")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "graft")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("building the CLI: %v\n%s", err, out)
	}
	for _, tpl := range projectTemplates {
		t.Run(tpl.name, func(t *testing.T) {
			work := t.TempDir()
			name := "app-" + tpl.name
			run := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.Command(args[0], args[1:]...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GOWORK=off")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
				}
			}
			run(work, bin, "new", name, "--template", tpl.name, "--replace", root)
			dir := filepath.Join(work, name)
			run(dir, "go", "build", "./...")
			run(dir, "go", "vet", "./...")
			run(dir, "go", "test", "-race", "-count=1", "./...")
			run(dir, bin, "generate", "--check", "./...")
			run(dir, bin, "check", "--offline", "--profile", "dev")
			run(dir, bin, "config", "validate", "--profile", "dev")
			if tpl.name != "worker" && tpl.name != "grpc" {
				run(dir, bin, "routes")
			}
		})
	}
}

// The modules a new project imports directly start at the versions Graft is tested with.
func TestTemplateDriverVersionsAreTheTestedOnes(t *testing.T) {
	mod, err := os.ReadFile("../../e2e/go.mod")
	if err != nil {
		t.Skip("not in the workspace")
	}
	for path, v := range map[string]string{"github.com/jackc/pgx/v5": pgxVersion, "modernc.org/sqlite": sqliteVersion, "google.golang.org/protobuf": protobufVersion} {
		if !strings.Contains(string(mod), path+" "+v) {
			t.Errorf("new projects get %s %s, but e2e tests another version: update the constant in new.go", path, v)
		}
	}
}

// latestRelease, the version a development build of the CLI pins new projects
// to, must not fall behind the newest release tag: bump it when releasing.
func TestLatestReleaseIsCurrent(t *testing.T) {
	out, err := exec.Command("git", "tag", "-l", "v*").Output()
	if err != nil {
		t.Skip("no git here")
	}
	newest := ""
	for _, tag := range strings.Fields(string(out)) {
		if semverTag.MatchString(tag) && (newest == "" || semverLess(newest, tag)) {
			newest = tag
		}
	}
	if newest == "" {
		t.Skip("no release tags in this checkout (a shallow clone)")
	}
	if semverLess(latestRelease, newest) {
		t.Fatalf("latestRelease is %s but %s is released: update it in new.go", latestRelease, newest)
	}
	if !semverTag.MatchString(graftRelease()) {
		t.Fatalf("graftRelease() = %q is not a release version", graftRelease())
	}
}

// semverLess compares two vX.Y.Z versions.
func semverLess(a, b string) bool {
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := range 3 {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x < y
		}
	}
	return false
}
