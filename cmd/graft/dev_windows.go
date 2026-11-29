//go:build windows

package main

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

// Windows has no SIGTERM for console programs: stopping is a kill.
func signalTerm(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
