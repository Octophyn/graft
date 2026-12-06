package db

import (
	"strings"
	"testing"
)

// Query files are developer input, but they are parsed at startup by every
// application: no input may panic, and whatever parses must be consistent.
func FuzzParseQueryFile(f *testing.F) {
	for _, s := range []string{
		"-- name: A :one\nSELECT 1 WHERE x = :x;\n",
		"-- doc\n-- name: B :many\n-- graft: readonly, timeout=2s, notnull(a,b), types(p=int64)\nSELECT a::text, $$ :no $$ FROM t WHERE id IN (:ids) AND s = ':lit' -- :c\n;\n",
		"-- name: C :copyfrom\nINSERT INTO t (a, b) VALUES (:a, :b);\n",
		"-- name: D :exec\nUPDATE t SET a := 1 /* :x */ WHERE b = ?;\n",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		qs, err := parseQueryFile("f.sql", src)
		if err != nil {
			return
		}
		for _, q := range qs {
			if !validQueryName(q.Name) {
				t.Fatalf("invalid name %q accepted", q.Name)
			}
			var b strings.Builder
			n := 0
			for _, p := range q.parts {
				if p.param != "" {
					n++
					b.WriteString(":" + p.param)
				} else {
					b.WriteString(p.text)
				}
			}
			for _, p := range q.Params {
				if p.Name == "" || p.Uses < 1 {
					t.Fatalf("parameter %+v in %q", p, q.SQL)
				}
			}
			if n == 0 && len(q.Params) > 0 {
				t.Fatalf("parameters without placeholders in %q", q.SQL)
			}
		}
	})
}
