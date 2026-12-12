package e2e

// The behaviour baseline of the v1 modules: what clients see, frozen the way
// api/*.txt freezes the Go API. Each case is one request to the running
// test app; its status, the headers that carry meaning and its body
// (normalised: keys sorted, ids masked) are compared with
// testdata/golden/behaviour.txt. A difference fails the test.
//
// A change in behaviour is a deliberate, reviewed act:
//
//	go test -run TestBehaviourBaseline -update .   # rewrite the baseline, then review its diff
//
// DevDocs/reference/stability.md: the envelope, the stable error codes, the statuses and the
// documented headers change only additively within v1.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/golden/behaviour.txt")

// goldenHeaders are the response headers that carry behaviour worth freezing.
var goldenHeaders = []string{
	"Content-Type", "Location", "Content-Location", "Allow", "Www-Authenticate", "Retry-After",
	"Cache-Control", "Etag", "Content-Disposition", "Vary", "X-Total-Count", "Link",
	"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Deprecation", "Sunset",
	"Access-Control-Allow-Origin", "Access-Control-Allow-Methods", "Access-Control-Allow-Headers", "Access-Control-Allow-Credentials",
}

type goldenCase struct {
	name, method, path, body string
	hdr                      []string
}

var volatile = regexp.MustCompile(`"(request_id|trace_id|csrf_token|access_token|id_token|refresh_token|next_cursor|prev_cursor)":\s*"[^"]*"`)

// timing masks measured durations (health checks report how long they took).
var timing = regexp.MustCompile(`"(duration_ms|duration|elapsed_ms|uptime_seconds)":\s*[-0-9.e+]+`)

// normalise makes a body comparable across runs: JSON is re-encoded with
// sorted keys and its per-request ids masked; anything else is kept as text.
func normalise(body string) string {
	var v any
	if json.Unmarshal([]byte(body), &v) == nil {
		b, _ := json.MarshalIndent(v, "", "  ")
		s := volatile.ReplaceAllString(string(b), `"$1": "<masked>"`)
		return timing.ReplaceAllString(s, `"$1": "<masked>"`)
	}
	return body
}

func TestBehaviourBaseline(t *testing.T) {
	base, _ := startApp(t)
	api := base + "/api/v1"
	admin := login(t, api, "ada", "lovelace")

	cases := []goldenCase{
		{name: "success envelope", method: "GET", path: "/api/v1/samples/builtin/gadgets?page=1&size=2"},
		{name: "unknown route", method: "GET", path: "/nope"},
		{name: "method not allowed", method: "POST", path: "/api/v1/users/1"},
		{name: "invalid parameter", method: "GET", path: "/api/v1/samples/params/abc"},
		{name: "validation failed", method: "POST", path: "/api/v1/users", body: `{"name":"A","email":"bad"}`},
		{name: "malformed json", method: "POST", path: "/api/v1/samples/orders", body: `{"customer":`},
		{name: "strict json", method: "PATCH", path: "/api/v1/samples/orders/1/status", body: `{"status":"shipped","extra":1}`},
		{name: "unsupported media type", method: "POST", path: "/api/v1/samples/uploads/profile", body: `{"name":"x"}`},
		{name: "created with location", method: "POST", path: "/api/v1/samples/builtin/created"},
		{name: "accepted", method: "POST", path: "/api/v1/samples/builtin/accepted"},
		{name: "no content", method: "DELETE", path: "/api/v1/samples/more/things/1"},
		{name: "with status", method: "GET", path: "/api/v1/samples/more/status?code=207"},
		{name: "redirect", method: "GET", path: "/api/v1/samples/builtin/go"},
		{name: "csv download", method: "GET", path: "/api/v1/samples/builtin/export.csv"},
		{name: "cached", method: "GET", path: "/api/v1/samples/builtin/cached"},
		{name: "not modified", method: "GET", path: "/api/v1/samples/builtin/cached", hdr: []string{"If-None-Match", `"gadget-1-v1"`}},
		{name: "invalid sort", method: "GET", path: "/api/v1/samples/builtin/gadgets?sort=password"},
		{name: "invalid cursor", method: "GET", path: "/api/v1/samples/builtin/gadgets/stream?cursor=forged"},
		{name: "unauthenticated", method: "DELETE", path: "/api/v1/users/1"},
		{name: "invalid credentials", method: "DELETE", path: "/api/v1/users/1", hdr: []string{"Authorization", "Bearer not-a-token"}},
		{name: "forbidden", method: "DELETE", path: "/api/v1/users/1", hdr: []string{"Authorization", login(t, api, "bob", "builder")}},
		{name: "authorised", method: "GET", path: "/api/v1/users?limit=1", hdr: []string{"Authorization", admin}},
		{name: "session required", method: "GET", path: "/api/v1/samples/browser/me"},
		{name: "teapot (custom error)", method: "GET", path: "/api/v1/samples/teapot"},
		{name: "recovered panic", method: "GET", path: "/panic"},
		{name: "cors preflight", method: "OPTIONS", path: "/api/v1/users", hdr: []string{"Origin", "http://localhost:3000", "Access-Control-Request-Method", "POST"}},
		{name: "liveness", method: "GET", path: "/healthz"},
		{name: "readiness", method: "GET", path: "/readyz"},
	}

	var out strings.Builder
	for _, c := range cases {
		r := call(t, c.method, base+c.path, c.body, c.hdr...)
		fmt.Fprintf(&out, "=== %s\n%s %s\n", c.name, c.method, c.path)
		if c.body != "" {
			fmt.Fprintf(&out, "> %s\n", c.body)
		}
		fmt.Fprintf(&out, "status: %d\n", r.code)
		for _, h := range sortedCopy(goldenHeaders) {
			if vs := r.hdr.Values(h); len(vs) > 0 {
				fmt.Fprintf(&out, "%s: %s\n", h, strings.Join(vs, ", "))
			}
		}
		if body := normalise(r.body); body != "" {
			fmt.Fprintf(&out, "\n%s\n", strings.TrimRight(body, "\n"))
		}
		out.WriteString("\n")
	}

	path := filepath.Join("testdata", "golden", "behaviour.txt")
	got := out.String()
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d cases): review its diff", path, len(cases))
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no baseline (%v): run go test -run TestBehaviourBaseline -update . and review it", err)
	}
	if !bytes.Equal(want, []byte(got)) {
		t.Fatalf("behaviour changed against %s:\n%s\nIf the change is intended and compatible (DevDocs/reference/stability.md), rerun with -update and review the diff.", path, firstDiff(string(want), got))
	}
}

func sortedCopy(s []string) []string { c := append([]string(nil), s...); sort.Strings(c); return c }

// firstDiff shows where two baselines first differ, with a little context.
func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			from := max(0, i-4)
			ctx := strings.Join(w[from:min(i, len(w))], "\n")
			return fmt.Sprintf("line %d:\n%s\n- %s\n+ %s", i+1, ctx, wl, gl)
		}
	}
	return "(identical lines, different bytes)"
}

var _ = http.MethodGet
