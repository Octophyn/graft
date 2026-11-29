package security

import (
	"context"
	"strings"
	"testing"
)

// FuzzJWTVerify: arbitrary strings presented as bearer tokens never panic the
// verifier, and never come back with claims unless they carry a valid signature.
func FuzzJWTVerify(f *testing.F) {
	key := []byte(secret32)
	valid := signForFuzz(key, `{"alg":"HS256","typ":"JWT"}`, `{"sub":"ada","exp":4102444800}`)
	f.Add(valid)
	f.Add(signForFuzz(key, `{"alg":"none"}`, `{"sub":"ada","exp":4102444800}`)[:len(valid)-43])
	f.Add(signForFuzz(key, `{"alg":"HS256","crit":["x"]}`, `{"sub":"ada","exp":4102444800}`))
	f.Add(signForFuzz(key, `{"alg":"HS256"}`, `{"sub":"ada","exp":1e300}`))
	f.Add("..")
	f.Add("a.b.c")
	f.Add(strings.Repeat("A", 100) + "." + strings.Repeat("B", 100) + "." + strings.Repeat("C", 100))
	f.Add("")
	v := hsVerifier(nil)
	f.Fuzz(func(t *testing.T, token string) {
		claims, err := v.verify(context.Background(), token)
		if err == nil && claims["sub"] != "ada" && claims["sub"] != nil {
			t.Fatalf("a token that was never signed with the key authenticated: %q -> %v", token, claims)
		}
		if err == nil {
			// Only a token carrying a correct signature may authenticate: re-sign what
			// was presented and require the same signature.
			parts := strings.Split(token, ".")
			if len(parts) != 3 {
				t.Fatalf("an unparseable token authenticated: %q", token)
			}
			m := newHMAC(hashes["256"], key)
			m.Write([]byte(parts[0] + "." + parts[1]))
			if got := enc.EncodeToString(m.Sum(nil)); strings.TrimRight(parts[2], "=") != got && !sameSignatureBytes(parts[2], got) {
				t.Fatalf("a token with the wrong signature authenticated: %q", token)
			}
		}
	})
}

// sameSignatureBytes reports whether two base64url strings decode to the same
// bytes (Go's decoder accepts non-canonical trailing bits, which does not make
// a forged token valid: the bytes are what is verified).
func sameSignatureBytes(a, b string) bool {
	x, err1 := enc.DecodeString(a)
	y, err2 := enc.DecodeString(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

func signForFuzz(key []byte, header, payload string) string {
	in := enc.EncodeToString([]byte(header)) + "." + enc.EncodeToString([]byte(payload))
	m := newHMAC(hashes["256"], key)
	m.Write([]byte(in))
	return in + "." + enc.EncodeToString(m.Sum(nil))
}
