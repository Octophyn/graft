package webauthn

import (
	"testing"
	"time"
)

func TestACeremonyChallengeIsSpentOnce(t *testing.T) {
	now := time.Now()
	p := &Passkeys{now: func() time.Time { return now }}
	exp := now.Add(5 * time.Minute).Unix()
	if !p.spend("c1", exp) || p.spend("c1", exp) {
		t.Fatal("a challenge is accepted once")
	}
	if !p.spend("c2", exp) {
		t.Fatal("another challenge is independent")
	}
}
