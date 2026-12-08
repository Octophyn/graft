package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// graft diagnose against the running application: traffic with a failing
// route during the window shows up as a finding with its error rate.
func TestGraftDiagnoseOnTheRunningApp(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the graft CLI")
	}
	base, _ := startApp(t)
	bin := filepath.Join(t.TempDir(), "graft")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/Octophyn/graft/cmd/graft").CombinedOutput(); err != nil {
		t.Fatalf("building the CLI: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "diagnose", "--url", base, "--window", "4s", "--slow", "100ms", "--json")
	var stdout strings.Builder
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // the first reading is taken
	get := func(path string) {
		res, err := http.Get(base + path)
		if err != nil {
			t.Error(err)
			return
		}
		_ = res.Body.Close()
	}
	for i := range 230 {
		if i < 25 {
			get("/panic")
		} else {
			get("/plain")
		}
	}
	var wg sync.WaitGroup
	for range 25 { // a slow route, called concurrently to stay inside the window
		wg.Go(func() { get("/api/v1/samples/slow?delay=300ms") })
	}
	wg.Wait()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("diagnose: %v\n%s", err, stdout.String())
	}
	var res struct {
		Findings []struct{ Severity, Area, Title, Evidence string } `json:"findings"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &res); err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	found, slow := false, false
	for _, f := range res.Findings {
		if f.Severity == "critical" && f.Area == "http" && strings.HasPrefix(f.Title, "GET /panic fails 100.0% of requests") {
			found = true
		}
		if f.Area == "http" && strings.HasPrefix(f.Title, "GET /api/v1/samples/slow is slow: p95") {
			slow = true
		}
		if f.Area == "http" && strings.Contains(f.Title, "/plain") {
			t.Errorf("a healthy route is not reported: %+v", f)
		}
	}
	if !found || !slow {
		t.Fatalf("the failing route (%v) and the slow one (%v) are reported:\n%s", found, slow, stdout.String())
	}
	if testing.Verbose() {
		t.Log(stdout.String())
	}
}
