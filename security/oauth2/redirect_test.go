package oauth2

import "testing"

func TestSafeReturnRefusesOpenRedirects(t *testing.T) {
	l := &Login{allowed: map[string]bool{"https://app.example.com": true}}
	for _, ok := range []string{"/dashboard", "/a?b=c", "https://app.example.com/x"} {
		if l.safeReturn(ok) != ok {
			t.Errorf("%q must be allowed", ok)
		}
	}
	for _, bad := range []string{"//evil.example", "/\t/evil.example", "/\n/evil.example", "/\\evil.example", "\\\\evil.example",
		"https://evil.example", "javascript:alert(1)", "/\x00/evil.example", "/\x7f/evil.example", "https://app.example.com.evil.example/"} {
		if got := l.safeReturn(bad); got != "" {
			t.Errorf("%q must be refused, got %q", bad, got)
		}
	}
}
