package main

import (
	"os"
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
