package main

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Every module of the workspace gets dependency updates: .github/dependabot.yml
// lists each directory of go.work, so a new module cannot be forgotten.
func TestDependabotCoversEveryModule(t *testing.T) {
	work, err := os.ReadFile("../../go.work")
	if err != nil {
		t.Skip("not in the repository checkout")
	}
	bot, err := os.ReadFile("../../.github/dependabot.yml")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^\s+- (/\S*)\s*$`).FindAllStringSubmatch(string(bot), -1) {
		listed[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`(?m)^\t(\.(?:/\S+)?)\s*$`).FindAllStringSubmatch(string(work), -1) {
		dir := "/" + strings.TrimPrefix(strings.TrimPrefix(m[1], "."), "/")
		if !listed[dir] {
			t.Errorf("module %s (go.work) is missing from .github/dependabot.yml", dir)
		}
	}
}

// benchMinimal is the sample application the command tests build and run.
// It is the bench/minimal package of another module, reachable only through
// the workspace (go.work): a module tested on its own, as scripts/release.sh
// tests each one (GOWORK=off), skips these tests.
func benchMinimal(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOWORK").Output()
	if gowork := strings.TrimSpace(string(out)); err != nil || gowork == "" || gowork == "off" {
		t.Skip("needs the workspace: bench/minimal is another module (GOWORK=off here)")
	}
	return "../../bench/minimal"
}
