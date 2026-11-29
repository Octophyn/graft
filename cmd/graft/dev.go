package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// cmdDev implements `graft dev [pkg] [flags] [-- app args]`: run the application
// and restart it whenever its source changes.
//
// It watches the module (and, in a workspace, every module in go.work, plus
// local replace targets), regenerates graft_gen.go when the project uses it,
// builds with `go build` (so the build cache makes rebuilds fast) and swaps
// the running process only when the build succeeds: a compile error is shown
// and the previous version keeps serving. Apps started this way run with
// GRAFT_DEV=1, which turns on the dev UI at /_graft/ and readable logs.
func cmdDev(args []string) error {
	o, err := parseDevArgs(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o.Out, o.AppOut, o.AppErr = os.Stderr, os.Stdout, os.Stderr
	o.Color = isTerminal(os.Stderr) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	o.Interactive = isTerminal(os.Stdin)
	return runDev(ctx, o)
}

// devOptions configure runDev.
type devOptions struct {
	Pkg      string        // package to build, default "."
	Dir      string        // directory to run in, default "."
	AppArgs  []string      // passed to the application
	Env      []string      // KEY=VALUE for the application
	Watch    []string      // extra directories to watch
	Generate bool          // run `graft generate` first when the project uses it
	Poll     time.Duration // how often to look for changes (default 150ms)
	Debounce time.Duration // quiet time after a change before rebuilding (default 100ms)
	Grace    time.Duration // how long a stopping app may take before it is killed (default 10s)

	Out         io.Writer // status messages
	AppOut      io.Writer
	AppErr      io.Writer
	Color       bool
	Interactive bool // read "r" / Enter / "q" from stdin
	In          io.Reader
}

func parseDevArgs(args []string) (devOptions, error) {
	o := devOptions{Generate: true, Pkg: "."}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			o.AppArgs = args[i+1:]
			return o, nil
		case a == "--no-generate":
			o.Generate = false
		case strings.HasPrefix(a, "--"):
			key, val, has := strings.Cut(a[2:], "=")
			switch key {
			case "env", "watch", "poll", "debounce", "grace":
			default:
				return o, fmt.Errorf("unknown flag --%s", key)
			}
			if !has {
				if i+1 >= len(args) {
					return o, fmt.Errorf("flag --%s needs a value", key)
				}
				i++
				val = args[i]
			}
			var err error
			switch key {
			case "env":
				if !strings.Contains(val, "=") {
					return o, fmt.Errorf("--env wants KEY=VALUE, got %q", val)
				}
				o.Env = append(o.Env, val)
			case "watch":
				o.Watch = append(o.Watch, val)
			case "poll":
				o.Poll, err = time.ParseDuration(val)
			case "debounce":
				o.Debounce, err = time.ParseDuration(val)
			case "grace":
				o.Grace, err = time.ParseDuration(val)
			}
			if err != nil {
				return o, fmt.Errorf("--%s: %v", key, err)
			}
		default:
			if o.Pkg != "." {
				return o, fmt.Errorf("unexpected argument %q (put arguments for the app after --)", a)
			}
			o.Pkg = a
		}
	}
	return o, nil
}

// ---- watching

// ignoredDir reports directories that never contain sources worth watching.
func ignoredDir(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "vendor" || name == "node_modules" || name == "testdata"
}

// watchedFile reports files whose change should rebuild or restart the app:
// Go sources and module files, and the configuration and embedded assets an app
// reads at startup. Tests, generated output and databases are left alone.
func watchedFile(name string) bool {
	switch name {
	case "go.mod", "go.sum", "go.work", ".env":
		return true
	case genFileName, docsGenFileName, "graft.api.json":
		return false
	}
	if strings.HasSuffix(name, "_test.go") {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".yaml", ".yml", ".toml", ".sql", ".json", ".html", ".css", ".js", ".tmpl", ".txt", ".env":
		return true
	}
	return false
}

type fileSig struct {
	mod  int64
	size int64
}

// scanTree records the watched files under roots.
func scanTree(roots []string) map[string]fileSig {
	out := map[string]fileSig{}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // a file vanishing mid-scan is just a change
			}
			if d.IsDir() {
				if path != root && ignoredDir(d.Name()) {
					return fs.SkipDir
				}
				return nil
			}
			if !watchedFile(d.Name()) {
				return nil
			}
			if info, err := d.Info(); err == nil {
				out[path] = fileSig{info.ModTime().UnixNano(), info.Size()}
			}
			return nil
		})
	}
	return out
}

// changedFiles lists paths added, removed or modified between two scans.
func changedFiles(old, cur map[string]fileSig) []string {
	var out []string
	for p, s := range cur {
		if o, ok := old[p]; !ok || o != s {
			out = append(out, p)
		}
	}
	for p := range old {
		if _, ok := cur[p]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// watch polls roots and sends each batch of changed files. It never drops a
// change: while the receiver is busy it waits, and the next scan is compared with
// the last snapshot that was delivered.
func watch(ctx context.Context, roots []string, every time.Duration) <-chan []string {
	ch := make(chan []string)
	snap := scanTree(roots)
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			cur := scanTree(roots)
			diff := changedFiles(snap, cur)
			if len(diff) == 0 {
				continue
			}
			select {
			case ch <- diff:
				snap = cur
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

// ---- what to watch

// watchRoots returns the directories to watch for the project in dir: every
// module of the enclosing go.work, or the module root plus the local targets of
// its replace directives, plus any extra directories asked for.
func watchRoots(dir string, extra []string) ([]string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var roots []string
	add := func(p string) {
		p = filepath.Clean(p)
		if st, err := os.Stat(p); err != nil || !st.IsDir() || seen[p] {
			return
		}
		seen[p] = true
		roots = append(roots, p)
	}
	if work := findUp(dir, "go.work"); work != "" {
		base := filepath.Dir(work)
		for _, u := range goWorkUses(work) {
			add(resolveFrom(base, u))
		}
	}
	if mod := findUp(dir, "go.mod"); mod != "" {
		base := filepath.Dir(mod)
		add(base)
		for _, r := range goModLocalReplaces(mod) {
			add(resolveFrom(base, r))
		}
	}
	for _, e := range extra {
		add(resolveFrom(dir, e))
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("no go.mod or go.work found above %s", dir)
	}
	// A root inside another root is already watched.
	sort.Strings(roots)
	var top []string
	for _, r := range roots {
		if len(top) > 0 && (r == top[len(top)-1] || strings.HasPrefix(r, top[len(top)-1]+string(filepath.Separator))) {
			continue
		}
		top = append(top, r)
	}
	return top, nil
}

func resolveFrom(base, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

func findUp(dir, name string) string {
	for cur := dir; ; {
		p := filepath.Join(cur, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

// goWorkUses reads the directories of a go.work file's use directives.
func goWorkUses(path string) []string {
	return goModDirectives(path, "use", func(fields []string) []string {
		if len(fields) == 0 {
			return nil
		}
		return []string{fields[0]}
	})
}

// goModLocalReplaces returns replace targets that are directories ("=> ../x").
func goModLocalReplaces(path string) []string {
	return goModDirectives(path, "replace", func(fields []string) []string {
		for i, f := range fields {
			if f == "=>" && i+1 < len(fields) {
				t := fields[i+1]
				if strings.HasPrefix(t, ".") || filepath.IsAbs(t) {
					return []string{t}
				}
			}
		}
		return nil
	})
}

// goModDirectives extracts the entries of a directive that appears as a single
// line ("use ./x") or as a block ("use ( ... )").
func goModDirectives(path, directive string, entry func(fields []string) []string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	inBlock := false
	for _, line := range strings.Split(string(data), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(strings.NewReplacer("\"", "", "`", "").Replace(line))
		switch {
		case len(fields) == 0:
		case inBlock && fields[0] == ")":
			inBlock = false
		case inBlock:
			out = append(out, entry(fields)...)
		case fields[0] == directive && len(fields) == 2 && fields[1] == "(":
			inBlock = true
		case fields[0] == directive:
			out = append(out, entry(fields[1:])...)
		}
	}
	return out
}

// usesGeneratedCode reports whether any watched root contains a graft_gen.go:
// the project has opted in to `graft generate`.
func usesGeneratedCode(roots []string) bool {
	found := false
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || found {
				return fs.SkipAll
			}
			if d.IsDir() {
				if path != root && ignoredDir(d.Name()) {
					return fs.SkipDir
				}
				return nil
			}
			if d.Name() == genFileName {
				found = true
				return fs.SkipAll
			}
			return nil
		})
	}
	return found
}

// ---- the dev loop

type devLog struct {
	w     io.Writer
	color bool
}

func (l devLog) paint(code, s string) string {
	if !l.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (l devLog) say(code, format string, a ...any) {
	fmt.Fprintf(l.w, "%s %s\n", l.paint("36;1", "[graft]"), l.paint(code, fmt.Sprintf(format, a...)))
}

func (l devLog) info(format string, a ...any) { l.say("0", format, a...) }
func (l devLog) good(format string, a ...any) { l.say("32", format, a...) }
func (l devLog) warn(format string, a ...any) { l.say("33", format, a...) }
func (l devLog) fail(format string, a ...any) { l.say("31;1", format, a...) }
func (l devLog) dim(format string, a ...any)  { l.say("2", format, a...) }
func (l devLog) block(body string) {
	fmt.Fprintf(l.w, "%s\n", l.paint("31", strings.TrimRight(body, "\n")))
}

func summarise(files []string, roots []string) string {
	names := make([]string, 0, len(files))
	for _, f := range files {
		name := f
		for _, r := range roots {
			if rel, err := filepath.Rel(r, f); err == nil && !strings.HasPrefix(rel, "..") {
				name = rel
				break
			}
		}
		names = append(names, name)
	}
	if len(names) > 3 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:3], ", "), len(names)-3)
	}
	return strings.Join(names, ", ")
}

// child is the running application.
type child struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func (c *child) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// runDev is the dev loop; it returns when ctx ends.
func runDev(ctx context.Context, o devOptions) error {
	if o.Dir == "" {
		o.Dir = "."
	}
	if o.Poll <= 0 {
		o.Poll = 150 * time.Millisecond
	}
	if o.Debounce <= 0 {
		o.Debounce = 100 * time.Millisecond
	}
	if o.Grace <= 0 {
		o.Grace = 10 * time.Second
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.AppOut == nil {
		o.AppOut = io.Discard
	}
	if o.AppErr == nil {
		o.AppErr = io.Discard
	}
	lg := devLog{o.Out, o.Color}

	roots, err := watchRoots(o.Dir, o.Watch)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "graft-dev-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	bin := filepath.Join(tmp, "app")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}

	wctx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()
	changes := watch(wctx, roots, o.Poll)

	manual := make(chan struct{}, 1)
	quit := make(chan struct{})
	if o.Interactive {
		in := o.In
		if in == nil {
			in = os.Stdin
		}
		go func() {
			sc := bufio.NewScanner(in)
			for sc.Scan() {
				switch strings.TrimSpace(sc.Text()) {
				case "", "r":
					select {
					case manual <- struct{}{}:
					default:
					}
				case "q":
					close(quit)
					return
				}
			}
		}()
	}

	rel := make([]string, len(roots))
	for i, r := range roots {
		rel[i] = filepath.Base(r)
	}
	lg.info("watching %s", strings.Join(rel, ", "))
	if o.Interactive {
		lg.dim("Ctrl-C stops; Enter or r restarts; q quits")
	} else {
		lg.dim("Ctrl-C stops")
	}

	var cur *child
	exited := make(chan *child, 4)
	stopChild := func() {
		if cur == nil {
			return
		}
		if cur.alive() {
			terminate(cur, o.Grace)
		}
		cur = nil
	}
	defer stopChild()

	// start launches the freshly built binary; the previous one is gone first so
	// the new one can take its port.
	start := func(since time.Time) {
		stopChild()
		cmd := exec.Command(bin, o.AppArgs...)
		cmd.Dir = o.Dir
		cmd.Env = devEnv(o.Env)
		cmd.Stdout, cmd.Stderr = o.AppOut, o.AppErr
		setProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			lg.fail("could not start the app: %v", err)
			return
		}
		c := &child{cmd: cmd, done: make(chan struct{})}
		go func() {
			c.err = cmd.Wait()
			close(c.done)
			exited <- c
		}()
		cur = c
		lg.good("started pid %d (%s after the change)", cmd.Process.Pid, time.Since(since).Round(time.Millisecond))
	}

	// rebuild builds and, on success, restarts. It reports changes that arrive
	// during the build so the caller can start over.
	rebuild := func(files []string) (more []string, ok bool) {
		t0 := time.Now()
		if len(files) > 0 {
			lg.info("changed: %s", summarise(files, roots))
		}
		if o.Generate && usesGeneratedCode(appModuleRoots(o.Dir)) {
			if err := generateForDev(o, lg); err != nil {
				lg.fail("graft generate failed:\n%s", err)
				lg.warn("%s", whatNext(cur))
				return nil, false
			}
		}
		bctx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			out []byte
			err error
		}
		res := make(chan result, 1)
		lg.dim("building...")
		bt := time.Now()
		go func() {
			cmd := exec.CommandContext(bctx, "go", "build", "-o", bin, o.Pkg)
			cmd.Dir = o.Dir
			var b bytes.Buffer
			cmd.Stdout, cmd.Stderr = &b, &b
			err := cmd.Run()
			res <- result{b.Bytes(), err}
		}()
		select {
		case r := <-res:
			if r.err != nil {
				lg.fail("build failed:")
				lg.block(string(r.out))
				lg.warn("%s", whatNext(cur))
				return nil, false
			}
		case f := <-changes: // edited again while building: abandon this build
			cancel()
			<-res
			return f, false
		case <-ctx.Done():
			cancel()
			<-res
			return nil, false
		}
		lg.dim("built in %s", time.Since(bt).Round(time.Millisecond))
		start(t0)
		return nil, true
	}

	// settle waits for the files to stop changing.
	settle := func(files []string) []string {
		seen := map[string]bool{}
		for _, f := range files {
			seen[f] = true
		}
		t := time.NewTimer(o.Debounce)
		defer t.Stop()
		for {
			select {
			case more := <-changes:
				for _, f := range more {
					seen[f] = true
				}
				if !t.Stop() {
					select {
					case <-t.C:
					default:
					}
				}
				t.Reset(o.Debounce)
			case <-t.C:
				out := make([]string, 0, len(seen))
				for f := range seen {
					out = append(out, f)
				}
				sort.Strings(out)
				return out
			case <-ctx.Done():
				return nil
			}
		}
	}

	run := func(files []string) {
		for {
			more, _ := rebuild(files)
			if more == nil {
				return
			}
			files = settle(more)
		}
	}

	run(nil)
	for {
		select {
		case <-ctx.Done():
			lg.info("stopping")
			return nil
		case <-quit:
			lg.info("stopping")
			return nil
		case files := <-changes:
			run(settle(files))
		case <-manual:
			lg.info("restarting")
			run(nil)
		case c := <-exited:
			if c != cur {
				continue // an old process we stopped ourselves
			}
			cur = nil
			if c.err != nil {
				lg.warn("the app exited: %v", c.err)
			} else {
				lg.warn("the app exited")
			}
			lg.dim("waiting for a change (Enter or r restarts)")
		}
	}
}

func whatNext(cur *child) string {
	if cur != nil && cur.alive() {
		return "the previous version is still running; fix the error and save"
	}
	return "nothing is running; fix the error and save"
}

// devEnv is the environment of the application.
func devEnv(extra []string) []string {
	env := append(os.Environ(), "GRAFT_DEV=1")
	if os.Getenv("GRAFT_PROFILE") == "" {
		env = append(env, "GRAFT_PROFILE=dev")
	}
	return append(env, extra...)
}

// appModuleRoots is the module of the application being run. Only it is
// generated: a workspace can hold other modules (shared libraries, even the
// framework itself) that must not get generated files from here.
func appModuleRoots(dir string) []string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	if mod := findUp(abs, "go.mod"); mod != "" {
		return []string{filepath.Dir(mod)}
	}
	return nil
}

// generateForDev runs `graft generate` on the application's module, reporting
// through the dev log.
func generateForDev(o devOptions, lg devLog) error {
	var buf bytes.Buffer
	prevOut, prevErr := genOut, genErr
	genOut, genErr = &buf, &buf
	prevDocs := genDocs
	genDocs = false // docs are generated live while developing
	defer func() { genDocs = prevDocs }()
	defer func() { genOut, genErr = prevOut, prevErr }()
	for _, r := range appModuleRoots(o.Dir) {
		if err := cmdGenerate([]string{filepath.ToSlash(r) + "/..."}); err != nil {
			return fmt.Errorf("%s%v", buf.String(), err)
		}
	}
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "wrote ") {
			lg.dim("%s", line)
		}
	}
	return nil
}

// terminate asks the process (and its group) to exit and kills it after grace.
func terminate(c *child, grace time.Duration) {
	signalTerm(c.cmd)
	select {
	case <-c.done:
	case <-time.After(grace):
		killGroup(c.cmd)
		<-c.done
	}
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
