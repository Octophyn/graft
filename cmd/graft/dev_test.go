package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuf is an io.Writer that tests can wait on.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func (s *syncBuf) waitFor(t *testing.T, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(s.String(), substr) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in:\n%s", substr, s.String())
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseDevArgs(t *testing.T) {
	o, err := parseDevArgs([]string{"./cmd/api", "--env", "A=1", "--env=B=2", "--watch", "../lib", "--no-generate",
		"--poll", "50ms", "--debounce=10ms", "--grace", "2s", "--", "--port", "9000", "x"})
	if err != nil {
		t.Fatal(err)
	}
	if o.Pkg != "./cmd/api" || o.Generate || !reflect.DeepEqual(o.Env, []string{"A=1", "B=2"}) || !reflect.DeepEqual(o.Watch, []string{"../lib"}) ||
		o.Poll != 50*time.Millisecond || o.Debounce != 10*time.Millisecond || o.Grace != 2*time.Second ||
		!reflect.DeepEqual(o.AppArgs, []string{"--port", "9000", "x"}) {
		t.Fatalf("%+v", o)
	}
	if d, _ := parseDevArgs(nil); d.Pkg != "." || !d.Generate {
		t.Fatalf("defaults: %+v", d)
	}
	for _, bad := range [][]string{{"--nope"}, {"--env", "NOEQUALS"}, {"--poll", "soon"}, {"a", "b"}, {"--env"}} {
		if _, err := parseDevArgs(bad); err == nil {
			t.Errorf("%v must be rejected", bad)
		}
	}
}

func TestWatchedFilesAndIgnoredDirs(t *testing.T) {
	for _, f := range []string{"main.go", "go.mod", "go.sum", "go.work", "config.yaml", "config-dev.yml", ".env", "001_init.up.sql", "page.html", "app.js", "app.json"} {
		if !watchedFile(f) {
			t.Errorf("%s should trigger a rebuild", f)
		}
	}
	for _, f := range []string{"main_test.go", "graft_gen.go", "graft.api.json", "notes.md", "app.db", "app.db-wal", "binary", "README"} {
		if watchedFile(f) {
			t.Errorf("%s should not trigger a rebuild", f)
		}
	}
	for _, d := range []string{".git", "_build", "vendor", "node_modules", "testdata"} {
		if !ignoredDir(d) {
			t.Errorf("%s is ignored", d)
		}
	}
}

func TestScanAndDiff(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a.go"), "package a")
	write(t, filepath.Join(dir, "sub", "b.go"), "package b")
	write(t, filepath.Join(dir, "a_test.go"), "package a")
	write(t, filepath.Join(dir, ".git", "x.go"), "package x")
	write(t, filepath.Join(dir, "testdata", "y.go"), "package y")
	write(t, filepath.Join(dir, "app.db"), "binary")
	before := scanTree([]string{dir})
	if len(before) != 2 {
		t.Fatalf("only the two sources are watched: %v", before)
	}
	write(t, filepath.Join(dir, "a.go"), "package a // changed")
	write(t, filepath.Join(dir, "c.yaml"), "k: v")
	os.Remove(filepath.Join(dir, "sub", "b.go"))
	write(t, filepath.Join(dir, "a_test.go"), "package a // ignored")
	got := changedFiles(before, scanTree([]string{dir}))
	want := []string{filepath.Join(dir, "a.go"), filepath.Join(dir, "c.yaml"), filepath.Join(dir, "sub", "b.go")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("modified, added and removed files, nothing else:\n got %v\nwant %v", got, want)
	}
	if len(changedFiles(before, before)) != 0 {
		t.Fatal("no change, no event")
	}
}

func TestWatcherDeliversEveryChange(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a.go"), "package a")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := watch(ctx, []string{dir}, 10*time.Millisecond)
	write(t, filepath.Join(dir, "a.go"), "package a // 1")
	select {
	case f := <-ch:
		if len(f) != 1 || filepath.Base(f[0]) != "a.go" {
			t.Fatal(f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
	// A change made while the receiver is busy is held, not lost.
	write(t, filepath.Join(dir, "b.go"), "package b")
	time.Sleep(60 * time.Millisecond)
	select {
	case f := <-ch:
		if len(f) != 1 || filepath.Base(f[0]) != "b.go" {
			t.Fatal(f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the change made while busy was lost")
	}
}

func TestWatchRootsFromWorkspaceAndReplaces(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "go.work"), "go 1.27\n\nuse (\n\t./app\n\t./libs/core // the core\n)\nuse ./tools\n")
	for _, d := range []string{"app", "libs/core", "tools", "other"} {
		write(t, filepath.Join(root, d, "go.mod"), "module example.com/"+filepath.Base(d)+"\n")
	}
	got, err := watchRoots(filepath.Join(root, "app"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(root, "app"), filepath.Join(root, "libs/core"), filepath.Join(root, "tools")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("every workspace module:\n got %v\nwant %v", got, want)
	}

	// Without a workspace: the module and its local replace targets.
	solo := t.TempDir()
	write(t, filepath.Join(solo, "svc", "go.mod"), "module example.com/svc\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\nreplace example.com/remote => example.com/fork v1.0.0\n")
	write(t, filepath.Join(solo, "lib", "go.mod"), "module example.com/lib\n")
	got, err = watchRoots(filepath.Join(solo, "svc"), []string{"../extra"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{filepath.Join(solo, "lib"), filepath.Join(solo, "svc")}) {
		t.Fatalf("%v (a replace to a module path is not a directory; a missing extra is skipped)", got)
	}
	if _, err := watchRoots(t.TempDir(), nil); err == nil {
		t.Fatal("outside any module there is nothing to watch")
	}
	// A directory inside a watched one is not watched twice.
	write(t, filepath.Join(solo, "svc", "inner", "go.mod"), "module example.com/inner\n")
	got, _ = watchRoots(filepath.Join(solo, "svc"), []string{"inner"})
	for _, g := range got {
		if strings.HasSuffix(g, "inner") {
			t.Fatalf("nested root: %v", got)
		}
	}
}

func TestUsesGeneratedCode(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "main.go"), "package main")
	if usesGeneratedCode([]string{dir}) {
		t.Fatal("nothing generated yet")
	}
	write(t, filepath.Join(dir, "internal", "x", genFileName), "package x")
	if !usesGeneratedCode([]string{dir}) {
		t.Fatal("the project opted in")
	}
}

// ---- the whole loop, with a real go build

const devApp = `package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
)

func main() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	fmt.Printf("listening http://%%s version=%d dev=%%s foo=%%s args=%%v\n", ln.Addr(), os.Getenv("GRAFT_DEV"), os.Getenv("FOO"), os.Args[1:])
	%s
	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "v%d") }))
}
`

func app(version int, extra string) string { return fmt.Sprintf(devApp, version, extra, version) }

var addrRe = regexp.MustCompile(`listening (http://[^ ]+) version=(\d+)`)

func lastAddr(s string) (addr string, version string) {
	m := addrRe.FindAllStringSubmatch(s, -1)
	if len(m) == 0 {
		return "", ""
	}
	return m[len(m)-1][1], m[len(m)-1][2]
}

func fetch(addr string) (string, error) {
	c := http.Client{Timeout: time.Second}
	res, err := c.Get(addr)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b), nil
}

func TestDevRestartsOnChangeAndSurvivesBuildErrorsAndCrashes(t *testing.T) {
	if testing.Short() {
		t.Skip("builds real programs")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "go.mod"), "module example.com/devapp\n\ngo 1.27\n")
	mainGo := filepath.Join(dir, "main.go")
	write(t, mainGo, app(1, ""))

	var status, appOut syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runDev(ctx, devOptions{Dir: dir, Pkg: ".", Out: &status, AppOut: &appOut, AppErr: &appOut, Generate: true,
			Env: []string{"FOO=bar"}, AppArgs: []string{"--x", "y"}, Poll: 20 * time.Millisecond, Debounce: 30 * time.Millisecond, Grace: 5 * time.Second})
	}()
	defer func() { cancel(); <-done }()

	// 1. first build and start, with the dev environment and arguments
	appOut.waitFor(t, "version=1", 60*time.Second)
	addr1, _ := lastAddr(appOut.String())
	if body, err := fetch(addr1); err != nil || body != "v1" {
		t.Fatalf("v1 serves: %q %v", body, err)
	}
	if out := appOut.String(); !strings.Contains(out, "dev=1") || !strings.Contains(out, "foo=bar") || !strings.Contains(out, "args=[--x y]") {
		t.Fatalf("GRAFT_DEV, --env and app arguments reach the app: %s", out)
	}
	status.waitFor(t, "started pid", 5*time.Second)

	// 2. an edit rebuilds and swaps the process
	write(t, mainGo, app(2, ""))
	appOut.waitFor(t, "version=2", 60*time.Second)
	status.waitFor(t, "changed: main.go", 5*time.Second)
	addr2, _ := lastAddr(appOut.String())
	if body, err := fetch(addr2); err != nil || body != "v2" {
		t.Fatalf("v2 serves: %q %v", body, err)
	}
	if _, err := fetch(addr1); err == nil {
		t.Fatal("the old process must be gone")
	}

	// 3. a compile error is reported and the running version keeps serving
	write(t, mainGo, app(3, "var broken int = \"not an int\"; _ = broken"))
	status.waitFor(t, "build failed", 60*time.Second)
	status.waitFor(t, "cannot use", 5*time.Second) // the compiler's own message
	status.waitFor(t, "previous version is still running", 5*time.Second)
	if body, err := fetch(addr2); err != nil || body != "v2" {
		t.Fatalf("v2 keeps serving through a failed build: %q %v", body, err)
	}

	// 4. fixing it recovers
	write(t, mainGo, app(4, ""))
	appOut.waitFor(t, "version=4", 60*time.Second)
	addr4, _ := lastAddr(appOut.String())
	if body, err := fetch(addr4); err != nil || body != "v4" {
		t.Fatal(body, err)
	}

	// 5. an app that crashes at startup is reported once, not restarted in a loop
	write(t, mainGo, app(5, "os.Exit(3)"))
	appOut.waitFor(t, "version=5", 60*time.Second)
	status.waitFor(t, "the app exited: exit status 3", 5*time.Second)
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(appOut.String(), "version=5"); n != 1 {
		t.Fatalf("a crashing app must wait for the next change, ran %d times", n)
	}
	write(t, mainGo, app(6, ""))
	appOut.waitFor(t, "version=6", 60*time.Second)
	addr6, _ := lastAddr(appOut.String())

	// 6. stopping the tool stops the app
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	done <- nil
	if _, err := fetch(addr6); err == nil {
		t.Fatal("the app must stop with the tool")
	}
	if !strings.Contains(status.String(), "stopping") {
		t.Fatal(status.String())
	}
}

func TestDevCoalescesRapidEditsIntoOneBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds real programs")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "go.mod"), "module example.com/devapp\n\ngo 1.27\n")
	write(t, filepath.Join(dir, "main.go"), app(1, ""))
	write(t, filepath.Join(dir, "config.yaml"), "a: 1\n")
	var status, appOut syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runDev(ctx, devOptions{Dir: dir, Out: &status, AppOut: &appOut, AppErr: &appOut,
			Poll: 20 * time.Millisecond, Debounce: 250 * time.Millisecond, Grace: 5 * time.Second})
	}()
	defer func() { cancel(); <-done }()
	appOut.waitFor(t, "version=1", 60*time.Second)
	// a save-all touches several files within the debounce window
	write(t, filepath.Join(dir, "main.go"), app(2, ""))
	write(t, filepath.Join(dir, "config.yaml"), "a: 2\n")
	write(t, filepath.Join(dir, "extra.go"), "package main\n")
	appOut.waitFor(t, "version=2", 60*time.Second)
	time.Sleep(400 * time.Millisecond)
	if n := strings.Count(status.String(), "built in"); n != 2 {
		t.Fatalf("the first build plus ONE for the whole batch, got %d builds:\n%s", n, status.String())
	}
	if !strings.Contains(status.String(), "3 files") && !strings.Contains(status.String(), "and ") && !strings.Contains(status.String(), ", ") {
		t.Fatalf("the change summary names the files: %s", status.String())
	}
}

func TestDevFailsClearlyWithoutAModule(t *testing.T) {
	err := runDev(context.Background(), devOptions{Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "go.mod") {
		t.Fatalf("%v", err)
	}
}

func TestOnlyTheAppsModuleIsGenerated(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "go.work"), "go 1.27\n\nuse (\n\t./app\n\t./lib\n)\n")
	write(t, filepath.Join(root, "app", "go.mod"), "module example.com/app\n")
	write(t, filepath.Join(root, "app", "main.go"), "package main")
	write(t, filepath.Join(root, "lib", "go.mod"), "module example.com/lib\n")
	write(t, filepath.Join(root, "lib", genFileName), "package lib")
	got := appModuleRoots(filepath.Join(root, "app"))
	if len(got) != 1 || got[0] != filepath.Join(root, "app") {
		t.Fatalf("%v", got)
	}
	if usesGeneratedCode(got) {
		t.Fatal("a sibling module's generated file must not make the app generate (or be generated from here)")
	}
	roots, _ := watchRoots(filepath.Join(root, "app"), nil)
	if len(roots) != 2 {
		t.Fatalf("both modules are still watched for changes: %v", roots)
	}
	if appModuleRoots(t.TempDir()) != nil {
		t.Fatal("outside a module there is nothing to generate")
	}
}
