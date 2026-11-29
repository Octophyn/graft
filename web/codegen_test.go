package web

import (
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
)

// NextQuery must see exactly the pairs url.ParseQuery sees.
func TestNextQueryMatchesParseQuery(t *testing.T) {
	pieces := []string{"a", "b", "ab", "=", "&", "&&", "1", "x y", "%41", "%2B", "%zz", "%", "%4", "+", ";", "a=b", "=v", "k=", "日本", "%E6%97%A5", "%ff", "a=1&a=2"}
	r := rand.New(rand.NewPCG(5, 6))
	for i := 0; i < 20000; i++ {
		var sb strings.Builder
		for range 1 + r.IntN(7) {
			sb.WriteString(pieces[r.IntN(len(pieces))])
		}
		raw := sb.String()
		want, _ := url.ParseQuery(raw) // errors only mean "some pairs were skipped"; the rest are returned
		got := map[string][]string{}
		for rest := raw; rest != ""; {
			var k, v string
			var ok bool
			k, v, rest, ok = NextQuery(rest)
			if ok {
				got[k] = append(got[k], v)
			}
		}
		if len(got) != len(want) {
			t.Fatalf("%q: got %v want %v", raw, got, want)
		}
		for k, vs := range want {
			if strings.Join(got[k], "\x00") != strings.Join(vs, "\x00") {
				t.Fatalf("%q: key %q got %q want %q", raw, k, got[k], vs)
			}
		}
	}
}

func TestParseHelpersMatchTheReflectiveMessages(t *testing.T) {
	if _, err := ParseInt[int]("x", 64); err == nil || err.Error() != `invalid integer "x"` {
		t.Fatal(err)
	}
	if _, err := ParseUint[uint8]("300", 8); err == nil || err.Error() != `invalid unsigned integer "300"` {
		t.Fatal(err)
	}
	if _, err := ParseFloat[float64]("z", 64); err == nil || err.Error() != `invalid number "z"` {
		t.Fatal(err)
	}
	if _, err := ParseBool("maybe"); err == nil || err.Error() != `invalid boolean "maybe"` {
		t.Fatal(err)
	}
	if _, err := ParseDuration("soon"); err == nil || err.Error() != `invalid duration "soon"` {
		t.Fatal(err)
	}
	if _, err := ParseTime("yesterday"); err == nil || err.Error() != `invalid value "yesterday"` {
		t.Fatal(err)
	}
	if got := SplitList([]string{" a , b ,c"}); strings.Join(got, "|") != "a|b|c" {
		t.Fatalf("%q", got)
	}
	if got := SplitList([]string{"a,b", "c"}); strings.Join(got, "|") != "a,b|c" {
		t.Fatalf("repeated values are not re-split: %q", got)
	}
}
