package main

import (
	"strings"
	"testing"
	"time"
)

// graft diagnose parses what a remote endpoint sends: no input may panic, and
// a parsed sample keeps its name and labels.
func FuzzParseMetrics(f *testing.F) {
	f.Add("# HELP x\nx{a=\"1\",b=\"q\\\"\\\\\\n\"} 3\ny 4.5 1700000000\nz{le=\"+Inf\"} +Inf\n")
	f.Add("h_bucket{le=\"0.1\"} 1\nh_bucket{le=\"+Inf\"} NaN\n")
	f.Fuzz(func(t *testing.T, text string) {
		s, err := parseMetrics(strings.NewReader(text), time.Now())
		if err != nil {
			return
		}
		for name, smps := range s.byName {
			for _, smp := range smps {
				if smp.name != name || name == "" {
					t.Fatalf("sample %+v under %q", smp, name)
				}
			}
		}
		_ = quantile(s, s, "h", 0.95)
	})
}
