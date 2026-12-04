package actuator

import (
	"testing"
	"time"
)

func TestActuatorTokenRotationKeepsAGrace(t *testing.T) {
	now := time.Now()
	k := newTokenKeys("old-token-0123456789")
	k.now = func() time.Time { return now }
	if !k.valid("old-token-0123456789") || k.valid("new-token-0123456789") || k.valid("") {
		t.Fatal("before rotation only the configured token is valid")
	}
	if !k.rotate("new-token-0123456789", 5*time.Minute) || k.rotate("new-token-0123456789", time.Minute) {
		t.Fatal("rotate reports a change only when the token changed")
	}
	if !k.valid("new-token-0123456789") || !k.valid("old-token-0123456789") {
		t.Fatal("during the grace both tokens are valid")
	}
	now = now.Add(6 * time.Minute)
	if !k.valid("new-token-0123456789") || k.valid("old-token-0123456789") {
		t.Fatal("after the grace only the new token is valid")
	}
}
