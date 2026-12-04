package security

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestJWTSecretRotationKeepsAGrace(t *testing.T) {
	oldSecret, newSecret := strings.Repeat("o", 32), strings.Repeat("n", 32)
	v, _, err := buildVerifier(Config{JWT: JWTConfig{Secret: oldSecret, RequireExpiry: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := v.keys.(*hmacKeys)
	now := time.Now()
	keys.now = func() time.Time { return now }
	s := &Security{cfg: Config{JWT: JWTConfig{Secret: oldSecret}}, hmac: keys}
	iss, err := s.Issuer(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	before, _, err := iss.Issue("alice", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := v.verify(ctx, before); err != nil {
		t.Fatalf("before rotation: %v", err)
	}

	keys.rotate([]byte(newSecret), 5*time.Minute)
	after, _, _ := iss.Issue("bob", nil, nil, nil)
	if _, err := v.verify(ctx, after); err != nil {
		t.Fatalf("the module's issuer signs with the rotated secret: %v", err)
	}
	if _, err := v.verify(ctx, before); err != nil {
		t.Fatalf("a token signed with the previous secret is accepted during the grace: %v", err)
	}
	now = now.Add(6 * time.Minute)
	if _, err := v.verify(ctx, before); err == nil {
		t.Fatal("after the grace the previous secret is no longer accepted")
	}
	if _, err := v.verify(ctx, after); err != nil {
		t.Fatalf("the current secret keeps working: %v", err)
	}
	// A token signed with neither is refused throughout.
	other, _ := NewIssuer(strings.Repeat("x", 32), "", "", time.Hour)
	forged, _, _ := other.Issue("mallory", nil, nil, nil)
	if _, err := v.verify(ctx, forged); err == nil {
		t.Fatal("a token signed with another secret is accepted")
	}
}
