package test

import (
	"testing"
	"time"
)

// Eventually polls cond until it returns true, failing the test with msg if it
// does not within timeout. Use it for asynchronous effects (a job ran, a
// message was consumed) instead of sleeping.
func Eventually(t testing.TB, timeout time.Duration, cond func() bool, msg string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("test: not satisfied within %s: "+msg, append([]any{timeout}, args...)...)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Eventually is Eventually with a default 5 second timeout.
func (a *App) Eventually(cond func() bool, msg string, args ...any) {
	a.t.Helper()
	Eventually(a.t, 5*time.Second, cond, msg, args...)
}
