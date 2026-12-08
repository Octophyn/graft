package graft

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Octophyn/graft/config"
)

// Environment variables the graft CLI uses to run an application in a
// non-serving "tool mode": the app is built and wired exactly as in
// production (so the report is truthful) but never started.
const (
	EnvBuildDocs = "GRAFT_BUILD_DOCS" // directory: write documentation artifacts, then exit
	EnvInspect   = "GRAFT_INSPECT"    // file: write the inspection report as JSON, then exit
	EnvTool      = "GRAFT_TOOL"       // "<name> [args...]": run that tool command (see ToolRunner), then exit
)

// ToolRunner is implemented by components that offer operator commands, run as
//
//	GRAFT_TOOL="migrate up" ./app
//
// (or through the graft CLI). The application is built and wired as in
// production, but nothing is started: no server, no lifecycle hooks. Each
// ToolRunner is offered the command; the one that recognises it runs it, writes
// its report to out and returns handled=true. A non-nil error exits non-zero.
//
// Experimental: the protocol between the graft CLI and applications.
type ToolRunner interface {
	RunTool(ctx context.Context, name string, args []string, out io.Writer) (handled bool, err error)
}

// runTool offers the command in spec to every ToolRunner. The spec
// "console" reads commands from standard input instead, one per line, and
// runs each in this one wired application until "exit" or end of input.
func (a *App) runTool(spec string) error {
	fields := strings.Fields(spec)
	if len(fields) == 0 {
		return fmt.Errorf("%s is empty", EnvTool)
	}
	if len(fields) == 1 && fields[0] == "console" {
		return a.console(os.Stdin, os.Stdout, os.Stderr)
	}
	return a.dispatchTool(fields, os.Stdout)
}

func (a *App) dispatchTool(fields []string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	for _, inst := range a.container.Instances() {
		r, ok := inst.(ToolRunner)
		if !ok {
			continue
		}
		handled, err := r.RunTool(ctx, fields[0], fields[1:], out)
		if handled {
			return err
		}
	}
	return fmt.Errorf("no component of this application handles the tool command %q (is the module that provides it installed?)", fields[0])
}

const consoleHelp = `Commands are the graft operator commands without "graft", for example:
  migrate status | db query SELECT count(*) FROM users | db schema
  jobs stats | outbox status | cache invalidate products 42 --yes
and any command your application registers. Commands that change data need
--yes, as on the command line. exit (or Ctrl-D) leaves.`

// console is the interactive form of tool mode: the application is wired
// once and each line is a tool command. A failing command is reported and
// the console goes on.
func (a *App) console(in io.Reader, out, prompt io.Writer) error {
	fmt.Fprintf(prompt, "%s console (profile %s). help lists commands, exit leaves.\n", a.info.Name, a.info.Profile)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for {
		fmt.Fprint(prompt, "graft> ")
		if !sc.Scan() {
			fmt.Fprintln(prompt)
			return sc.Err()
		}
		fields := strings.Fields(sc.Text())
		switch {
		case len(fields) == 0:
			continue
		case fields[0] == "exit" || fields[0] == "quit":
			return nil
		case fields[0] == "help":
			fmt.Fprintln(out, consoleHelp)
			continue
		}
		if err := a.dispatchTool(fields, out); err != nil {
			fmt.Fprintln(prompt, "error:", err)
		}
	}
}

// Describer is implemented by components that can emit build artifacts
// (for example the web module's API descriptor and static docs site).
//
// Experimental: the protocol between the graft CLI and applications.
type Describer interface {
	Artifacts() (map[string][]byte, error)
}

// Report is what `graft doctor` reads: a static view of the wired application.
//
// Experimental: the protocol between the graft CLI and applications.
type Report struct {
	App       Info           `json:"app"`
	Modules   []string       `json:"modules"`
	Graph     []string       `json:"graph"`   // "type: dependencies"
	Startup   []string       `json:"startup"` // lifecycle components in start order
	Config    []config.Entry `json:"config"`
	Artifacts []string       `json:"artifacts,omitempty"`
	// Conditions lists every graft.When group and whether it was applied.
	Conditions []ConditionReport `json:"conditions,omitempty"`
	// ConfigDir is the directory the configuration files are read from.
	ConfigDir string `json:"config_dir,omitempty"`
	// GoVersion is the Go the application was built with (runtime.Version).
	GoVersion string `json:"go_version,omitempty"`
}

// Inspect returns the static report for a built (not started) application.
func (a *App) Inspect() Report {
	r := Report{App: a.info, Graph: a.container.Graph(), Config: a.cfg.Explain(), Conditions: a.conditions, ConfigDir: a.configDir,
		GoVersion: runtime.Version()}
	if r.ConfigDir == "" {
		r.ConfigDir = "."
	}
	for _, m := range a.modules {
		r.Modules = append(r.Modules, m.name)
	}
	for _, s := range a.steps {
		r.Startup = append(r.Startup, s.name)
	}
	if arts, err := a.Artifacts(); err == nil {
		for n := range arts {
			r.Artifacts = append(r.Artifacts, n)
		}
		sort.Strings(r.Artifacts)
	}
	return r
}

// Artifacts collects artifacts from every Describer component.
func (a *App) Artifacts() (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, inst := range a.container.Instances() {
		d, ok := inst.(Describer)
		if !ok {
			continue
		}
		arts, err := d.Artifacts()
		if err != nil {
			return nil, fmt.Errorf("%T: %w", inst, err)
		}
		for name, data := range arts {
			out[name] = data
		}
	}
	return out, nil
}

// toolMode handles the CLI environment variables. It reports whether the
// process should exit instead of serving.
func (a *App) toolMode() (bool, error) {
	if spec := os.Getenv(EnvTool); spec != "" {
		return true, a.runTool(spec)
	}
	if dir := os.Getenv(EnvBuildDocs); dir != "" {
		arts, err := a.Artifacts()
		if err != nil {
			return true, err
		}
		if len(arts) == 0 {
			return true, fmt.Errorf("this application produces no documentation artifacts (is the web module installed?)")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return true, err
		}
		for name, data := range arts {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	if file := os.Getenv(EnvInspect); file != "" {
		data, err := json.MarshalIndent(a.Inspect(), "", "  ")
		if err != nil {
			return true, err
		}
		return true, os.WriteFile(file, data, 0o644)
	}
	return false, nil
}
