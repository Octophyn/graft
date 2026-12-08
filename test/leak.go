package test

import (
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

// goroutines returns the stacks of all goroutines, normalised so that two
// goroutines started at the same place compare equal.
func goroutines() map[string][]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := map[string][]string{}
	for _, g := range strings.Split(strings.TrimSpace(string(buf)), "\n\n") {
		raw := g
		key := normalise(g)
		if benign(key) {
			continue
		}
		out[key] = append(out[key], raw)
	}
	return out
}

var (
	hexRe  = regexp.MustCompile(`0x[0-9a-f]+`)
	lineRe = regexp.MustCompile(`(\.go):\d+`)
	idRe   = regexp.MustCompile(`goroutine \d+`)
	argsRe = regexp.MustCompile(`\((?:[^()]*)\)$`)
)

func normalise(stack string) string {
	var keep []string
	for i, line := range strings.Split(stack, "\n") {
		if i == 0 { // "goroutine 12 [chan receive, 3 minutes]:" is not part of the identity
			continue
		}
		if strings.HasPrefix(line, "\t") { // file:line frames: keep the file only
			line = lineRe.ReplaceAllString(hexRe.ReplaceAllString(line, ""), "$1")
			keep = append(keep, strings.TrimSpace(line))
			continue
		}
		line = idRe.ReplaceAllString(line, "goroutine")
		line = argsRe.ReplaceAllString(line, "()")
		keep = append(keep, line)
	}
	return strings.Join(keep, "\n")
}

// benign goroutines belong to the test runner or the runtime, or are idle HTTP
// keep-alive connections that close on their own.
func benign(key string) bool {
	for _, s := range []string{
		"testing.(*T).Run", "testing.tRunner", "testing.(*M).", "testing.runTests", "testing.(*B).",
		"os/signal.", "runtime.ensureSigM", "runtime/trace.", "runtime.goexit0", "runtime.gcBgMarkWorker",
		"net/http.(*persistConn)", "net/http.(*Transport)", "internal/poll.", "go.opentelemetry.io/otel/sdk/trace.(*batchSpanProcessor)",
	} {
		if strings.Contains(key, s) {
			return true
		}
	}
	return !strings.Contains(key, "\n") // a goroutine with no frames is the runtime's
}

// leakedGoroutines waits up to wait for the goroutines that were not running
// before to finish, and returns the stacks of those that did not.
func leakedGoroutines(before map[string][]string, wait time.Duration) []string {
	deadline := time.Now().Add(wait)
	for {
		now := goroutines()
		var extra []string
		for key, stacks := range now {
			if n := len(stacks) - len(before[key]); n > 0 {
				extra = append(extra, newest(stacks, before[key], n)...)
			}
		}
		if len(extra) == 0 || time.Now().After(deadline) {
			sort.Strings(extra)
			return extra
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newest picks n of stacks that were not running before (by goroutine id),
// so a report shows the goroutines that leaked, not older ones started at the
// same place.
func newest(stacks, before []string, n int) []string {
	old := map[string]bool{}
	for _, s := range before {
		old[goroutineID(s)] = true
	}
	var out []string
	for _, s := range stacks {
		if !old[goroutineID(s)] && len(out) < n {
			out = append(out, s)
		}
	}
	for _, s := range stacks { // ids reused: fill up with any
		if len(out) >= n {
			break
		}
		if old[goroutineID(s)] {
			out = append(out, s)
		}
	}
	return out
}

// goroutineID is the "goroutine 12" of a stack's first line.
func goroutineID(stack string) string {
	return idRe.FindString(stack)
}

func joinStacks(s []string) string { return strings.Join(s, "\n\n") }
