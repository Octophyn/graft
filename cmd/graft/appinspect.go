package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Octophyn/graft"
)

// inspectApp builds the application in pkg and has it describe itself without
// starting (tool mode): the wiring report, and, when the app produces
// documentation artifacts, its API descriptor. profile, when set, is the
// profile the app is built with, so configuration is bound and validated as
// it would be in that environment.
func inspectApp(pkg, profile string, withDescriptor bool) (graft.Report, map[string]any, error) {
	var env []string
	if profile != "" {
		env = append(env, "GRAFT_PROFILE="+profile)
	}
	tmp, err := os.MkdirTemp("", "graft-inspect-")
	if err != nil {
		return graft.Report{}, nil, err
	}
	defer os.RemoveAll(tmp)
	reportFile := filepath.Join(tmp, "report.json")
	if err := runApp(pkg, append(env, graft.EnvInspect+"="+reportFile)...); err != nil {
		return graft.Report{}, nil, err
	}
	var rep graft.Report
	data, err := os.ReadFile(reportFile)
	if err != nil {
		return rep, nil, err
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		return rep, nil, err
	}
	if !withDescriptor || len(rep.Artifacts) == 0 {
		return rep, nil, nil
	}
	docsDir := filepath.Join(tmp, "docs")
	if err := runApp(pkg, append(env, graft.EnvBuildDocs+"="+docsDir)...); err != nil {
		return rep, nil, err
	}
	desc, err := loadDescriptor(filepath.Join(docsDir, "graft.api.json"))
	return rep, desc, err
}

// goCmd runs the go command with the given arguments in the current
// directory, streaming its output, with extra environment.
func goCmd(env []string, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// moduleName is the last element of the current module's path ("shop" for
// example.com/team/shop), the default name of binaries and images.
func moduleName() (string, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Path}}").Output()
	if err != nil {
		return "", fmt.Errorf("not inside a Go module (go list -m): %w", err)
	}
	lines := strings.Fields(string(out))
	if len(lines) == 0 {
		return "", fmt.Errorf("not inside a Go module")
	}
	path := lines[0]
	return path[strings.LastIndex(path, "/")+1:], nil
}
