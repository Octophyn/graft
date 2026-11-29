package ws

// The Autobahn testsuite (the reference conformance suite for RFC 6455), run
// in both directions against this package:
//
//	GRAFT_AUTOBAHN=1 go test -run Autobahn -v ./web/ws/
//
// It needs podman (or docker, via GRAFT_AUTOBAHN_RUNTIME) and the image
// crossbario/autobahn-testsuite. The compression cases (12.*, 13.*) are
// excluded: permessage-deflate is never negotiated. Reports are written to
// GRAFT_AUTOBAHN_REPORTS (default: a temporary directory). A case that the
// suite marks FAILED fails the test; NON-STRICT and INFORMATIONAL are logged.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const autobahnImage = "docker.io/crossbario/autobahn-testsuite:latest"

func autobahnEnv(t *testing.T) (runtime, reports string) {
	t.Helper()
	if os.Getenv("GRAFT_AUTOBAHN") != "1" {
		t.Skip("set GRAFT_AUTOBAHN=1 to run the Autobahn testsuite (needs podman)")
	}
	runtime = os.Getenv("GRAFT_AUTOBAHN_RUNTIME")
	if runtime == "" {
		runtime = "podman"
	}
	reports = os.Getenv("GRAFT_AUTOBAHN_REPORTS")
	if reports == "" {
		reports = t.TempDir()
	}
	return runtime, reports
}

// autobahnOptions allow the suite's largest messages (16 MiB in 9.*) and keep
// keepalive out of the way of its timing.
var autobahnOptions = Options{MaxMessageBytes: 32 << 20, PingInterval: -1, WriteTimeout: 30 * time.Second}

func echo(ctx context.Context, c *Conn) {
	for {
		t, msg, err := c.ReadMessage(ctx)
		if err != nil {
			return
		}
		if err := c.WriteMessage(ctx, t, msg); err != nil {
			return
		}
	}
}

// verdicts reads an Autobahn index.json and fails t on any FAILED case.
func verdicts(t *testing.T, path, agent string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no Autobahn report: %v", err)
	}
	var idx map[string]map[string]struct {
		Behavior      string `json:"behavior"`
		BehaviorClose string `json:"behaviorClose"`
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatal(err)
	}
	cases := idx[agent]
	if len(cases) == 0 {
		t.Fatalf("the report has no cases for %q", agent)
	}
	count := map[string]int{}
	var failed []string
	for id, c := range cases {
		count[c.Behavior]++
		if c.Behavior == "FAILED" || c.BehaviorClose == "FAILED" {
			failed = append(failed, fmt.Sprintf("%s (%s/%s)", id, c.Behavior, c.BehaviorClose))
		}
	}
	sort.Strings(failed)
	t.Logf("%s: %d cases: %v (report: %s)", agent, len(cases), count, filepath.Dir(path))
	if len(failed) > 0 {
		t.Errorf("%d case(s) failed: %s", len(failed), strings.Join(failed, ", "))
	}
}

// TestAutobahnServer runs the suite's fuzzing client against Accept.
func TestAutobahnServer(t *testing.T) {
	runtime, reports := autobahnEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{Options: autobahnOptions, Origins: []string{"*"}})
		if err != nil {
			return
		}
		echo(r.Context(), c)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	cfgDir := t.TempDir()
	cfg := map[string]any{
		"outdir":              "/reports/servers",
		"servers":             []map[string]any{{"agent": "graft-ws-server", "url": "ws://" + ln.Addr().String()}},
		"cases":               []string{"*"},
		"exclude-cases":       []string{"12.*", "13.*"},
		"exclude-agent-cases": map[string]any{},
	}
	writeJSON(t, filepath.Join(cfgDir, "fuzzingclient.json"), cfg)
	run(t, runtime, "--rm", "--network=host", "-v", cfgDir+":/config:Z", "-v", reports+":/reports:Z",
		autobahnImage, "wstest", "-m", "fuzzingclient", "-s", "/config/fuzzingclient.json")
	verdicts(t, filepath.Join(reports, "servers", "index.json"), "graft-ws-server")
}

// TestAutobahnClient runs Dial against the suite's fuzzing server.
func TestAutobahnClient(t *testing.T) {
	runtime, reports := autobahnEnv(t)
	port := freePort(t)
	cfgDir := t.TempDir()
	writeJSON(t, filepath.Join(cfgDir, "fuzzingserver.json"), map[string]any{
		"url":                 "ws://127.0.0.1:" + strconv.Itoa(port),
		"outdir":              "/reports/clients",
		"cases":               []string{"*"},
		"exclude-cases":       []string{"12.*", "13.*"},
		"exclude-agent-cases": map[string]any{},
	})
	name := "graft-autobahn-" + strconv.Itoa(port)
	run(t, runtime, "run", "-d", "--rm", "--name", name, "--network=host", "-v", cfgDir+":/config:Z", "-v", reports+":/reports:Z",
		autobahnImage, "wstest", "-m", "fuzzingserver", "-s", "/config/fuzzingserver.json")
	t.Cleanup(func() { _ = exec.Command(runtime, "rm", "-f", name).Run() })

	base := "ws://127.0.0.1:" + strconv.Itoa(port)
	ctx := context.Background()
	var n int
	deadline := time.Now().Add(60 * time.Second)
	for {
		c, _, err := Dial(ctx, base+"/getCaseCount", DialOptions{})
		if err == nil {
			_, msg, err := c.ReadMessage(ctx)
			c.CloseNow()
			if err == nil {
				n, _ = strconv.Atoi(string(msg))
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fuzzing server did not come up: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	for i := 1; i <= n; i++ {
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		c, _, err := Dial(cctx, fmt.Sprintf("%s/runCase?case=%d&agent=graft-ws-client", base, i), DialOptions{Options: autobahnOptions})
		if err == nil {
			echo(cctx, c)
			c.CloseNow()
		}
		cancel()
	}
	c, _, err := Dial(ctx, base+"/updateReports?agent=graft-ws-client", DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := c.ReadMessage(ctx); err != nil {
			if !IsNormalClose(err) && !errors.Is(err, ErrClosed) {
				t.Logf("updateReports: %v", err)
			}
			break
		}
	}
	c.CloseNow()
	time.Sleep(time.Second)
	verdicts(t, filepath.Join(reports, "clients", "index.json"), "graft-ws-client")
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, runtime string, args ...string) {
	t.Helper()
	if args[0] == "--rm" {
		args = append([]string{"run"}, args...)
	}
	cmd := exec.Command(runtime, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", runtime, strings.Join(args, " "), err, lastLines(string(out), 30))
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}
