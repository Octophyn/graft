package config

import (
	"strings"
	"testing"
	"time"
)

type fuzzSettings struct {
	Port    int     `validate:"min=1,max=65535"`
	Ratio   float64 `validate:"min=0,max=1"`
	On      bool
	Wait    time.Duration `validate:"min=1ms"`
	Tags    []string
	Mode    string `validate:"oneof=a b c"`
	Secret  string `secret:"true" validate:"min=8,oneof=correct-horse"`
	Count   uint8
	Pin     int           `secret:"true"`
	Timeout time.Duration `secret:"true"`
}

// FuzzBind: whatever text a config value holds, binding never panics, and the
// text of a secret never reaches an error message or the provenance listing.
func FuzzBind(f *testing.F) {
	for _, s := range []string{"1", "0", "-1", "99999999999999999999", "1.5", "NaN", "true", "yes", "1s", "5h30m", "", " ", "a,b,c", "a", "%", "\x00", "💥"} {
		f.Add(s, s, s)
	}
	f.Fuzz(func(t *testing.T, plain, secret, other string) {
		const marker = "SECRETMARKER7391"
		c := FromMap(map[string]any{"s": map[string]any{
			"port": plain, "ratio": plain, "on": plain, "wait": plain, "tags": plain, "mode": plain, "count": plain,
			"secret": marker + secret, "pin": marker + other, "timeout": marker + other,
		}})
		_, err := Bind[fuzzSettings](c, "s")
		if err != nil && strings.Contains(err.Error(), marker) {
			t.Fatalf("a secret value appears in the error:\n%v", err)
		}
		for _, e := range c.Explain() {
			if strings.Contains(e.Value, marker) {
				t.Fatalf("a secret value appears in the provenance listing: %s = %s", e.Key, e.Value)
			}
		}
	})
}
