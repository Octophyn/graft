package main

import (
	"fmt"
	"os"
	"os/exec"
)

// runApp runs `go run <pkg>` with extra environment, in the current directory.
// The application is built and wired normally but, because of the tool-mode
// variables, exits before serving.
func runApp(pkg string, env ...string) error { return runAppIn("", pkg, env...) }

// runAppIn is runApp with a working directory ("" = the current one).
func runAppIn(dir, pkg string, env ...string) error {
	if pkg == "" {
		pkg = "."
	}
	cmd := exec.Command("go", "run", pkg)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running %s failed: %w", pkg, err)
	}
	return nil
}
