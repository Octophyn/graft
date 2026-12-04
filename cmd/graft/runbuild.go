package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

const runUsage = `graft run [pkg] [--profile p] [-- app args]
  Build and run the application once, without watching for changes (graft dev
  does that). The profile is --profile, else $GRAFT_PROFILE, else the
  application's default: prod.`

// cmdRun runs the application in the foreground.
func cmdRun(args []string) error {
	appArgs := []string{}
	for i, a := range args {
		if a == "--" {
			appArgs, args = args[i+1:], args[:i]
			break
		}
	}
	pos, flags, err := parseArgs(args, "profile")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, runUsage)
	}
	pkg := "."
	if len(pos) > 0 {
		pkg = pos[0]
	}
	var env []string
	if p := flags["profile"]; p != "" {
		env = append(env, "GRAFT_PROFILE="+p)
	}
	return goCmd(env, append([]string{"run", pkg}, appArgs...)...)
}

const buildUsage = `graft build [pkg] [--out file] [--os goos] [--arch goarch] [--skip-check] [--offline]
            [--image] [--tag name:tag] [--push]
  The release build. Runs graft check first (--skip-check skips it; --offline
  skips its vulnerability scan), then a reproducible static binary: -trimpath,
  CGO_ENABLED=0, symbols stripped; Go records the module versions and the VCS
  revision and time in it (go version -m <binary> shows them). The default
  output is bin/<module name>. --image builds the project's Dockerfile with
  podman or docker, tagged --tag (default <module name>:<git describe>);
  --push pushes it.`

// cmdBuild produces the release binary and, optionally, the container image.
func cmdBuild(args []string) error {
	skipCheck, offline, image, push := hasBool(args, "skip-check"), hasBool(args, "offline"), hasBool(args, "image"), hasBool(args, "push")
	for _, b := range []string{"skip-check", "offline", "image", "push"} {
		args = stripBool(args, b)
	}
	pos, flags, err := parseArgs(args, "out", "os", "arch", "tag")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, buildUsage)
	}
	pkg := "."
	if len(pos) > 0 {
		pkg = pos[0]
	}
	name, err := moduleName()
	if err != nil {
		return err
	}
	if !skipCheck {
		checkArgs := []string{pkg}
		if offline {
			checkArgs = append(checkArgs, "--offline")
		}
		if err := cmdCheck(checkArgs); err != nil {
			return fmt.Errorf("%w (graft build --skip-check builds anyway)", err)
		}
	}
	out := flags["out"]
	if out == "" {
		out = filepath.Join("bin", name)
		if flags["os"] == "windows" || (flags["os"] == "" && runtime.GOOS == "windows") {
			out += ".exe"
		}
	}
	env := []string{"CGO_ENABLED=0"}
	if v := flags["os"]; v != "" {
		env = append(env, "GOOS="+v)
	}
	if v := flags["arch"]; v != "" {
		env = append(env, "GOARCH="+v)
	}
	fmt.Printf("==> go build %s -> %s\n", pkg, out)
	if err := goCmd(env, "build", "-trimpath", "-ldflags=-s -w", "-o", out, pkg); err != nil {
		return err
	}
	if fi, err := os.Stat(out); err == nil {
		fmt.Printf("built %s (%.1f MB)\n", out, float64(fi.Size())/(1<<20))
	}
	if !image {
		if push {
			return fmt.Errorf("--push needs --image")
		}
		return nil
	}
	return buildImage(name, flags["tag"], push)
}

// buildImage builds ./Dockerfile with podman (or docker) and optionally pushes it.
func buildImage(name, tag string, push bool) error {
	if _, err := os.Stat("Dockerfile"); err != nil {
		return fmt.Errorf("--image needs a Dockerfile in the current directory")
	}
	engine := ""
	for _, e := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(e); err == nil {
			engine = e
			break
		}
	}
	if engine == "" {
		return fmt.Errorf("--image needs podman or docker on PATH")
	}
	if tag == "" {
		version := "latest"
		if out, err := exec.Command("git", "describe", "--tags", "--always", "--dirty").Output(); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				version = v
			}
		}
		tag = name + ":" + version
	}
	run := func(args ...string) error {
		fmt.Printf("==> %s %s\n", engine, strings.Join(args, " "))
		cmd := exec.Command(engine, args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	if err := run("build", "-t", tag, "."); err != nil {
		return fmt.Errorf("%s build: %w", engine, err)
	}
	if push {
		if err := run("push", tag); err != nil {
			return fmt.Errorf("%s push: %w", engine, err)
		}
	}
	fmt.Printf("image %s\n", tag)
	return nil
}

// cmdVersion prints the CLI's version and the Graft modules the current
// project uses.
func cmdVersion([]string) error {
	v := "(devel)"
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		v = bi.Main.Version
	}
	fmt.Printf("graft %s (%s, %s/%s)\n", v, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Path}} {{.Version}}{{if .Replace}} => {{.Replace.Path}}{{end}}", "all")
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	out, err := cmd.Output()
	if err != nil {
		return nil // not inside a module: the CLI's version is all there is to say
	}
	var mods []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.HasPrefix(l, "github.com/Octophyn/graft") {
			mods = append(mods, "  "+l)
		}
	}
	if len(mods) > 0 {
		fmt.Println("this project uses:")
		fmt.Println(strings.Join(mods, "\n"))
	}
	return nil
}

const healthUsage = `graft health [--url http://localhost:8080] [--path /readyz] [--timeout 3s]
  Probe a running application: exits 0 when the endpoint answers 2xx, 1
  otherwise (for scripts and container health checks).`

// cmdHealth probes a running application's health endpoint.
func cmdHealth(args []string) error {
	_, flags, err := parseArgs(args, "url", "path", "timeout")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, healthUsage)
	}
	base, path := flags["url"], flags["path"]
	if base == "" {
		base = "http://localhost:8080"
	}
	if path == "" {
		path = "/readyz"
	}
	timeout := 3 * time.Second
	if t := flags["timeout"]; t != "" {
		if timeout, err = time.ParseDuration(t); err != nil {
			return fmt.Errorf("--timeout: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s%s: %w", base, path, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	fmt.Printf("%s%s: %d %s\n", base, path, res.StatusCode, strings.TrimSpace(string(body)))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("unhealthy: %d", res.StatusCode)
	}
	return nil
}
