package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestLintRules(t *testing.T) {
	src := `package p

import (
	"context"
	"fmt"
)

type DB struct{}

func (DB) Exec(ctx context.Context, q string, args ...any) error { return nil }
func (DB) Placeholder(n int) string                              { return "?" }

func handler(ctx context.Context, d DB, name string) {
	_ = d.Exec(ctx, "SELECT * FROM t WHERE name = '"+name+"'")         // flagged
	_ = d.Exec(ctx, fmt.Sprintf("SELECT * FROM t WHERE name = '%s'", name)) // flagged
	_ = d.Exec(ctx, "SELECT * FROM t WHERE a = "+d.Placeholder(1)+" AND b = 1", name) // placeholders: fine
	_ = d.Exec(ctx, "SELECT 1 "+"FROM t")                                  // literals: fine
	_ = d.Exec(context.Background(), "SELECT 1")                          // flagged: ctx is in scope
	// graft:ignore background-context (a detached audit write)
	_ = d.Exec(context.TODO(), "SELECT 1")
	go func() { _ = context.Background() }()                               // a closure without ctx: fine
}

func main() { _ = context.Background() } // no ctx parameter: fine
`
	path := filepath.Join(t.TempDir(), "p.go")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := lintFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range got {
		lines = append(lines, f.rule+":"+strconv.Itoa(f.pos.Line))
	}
	sort.Strings(lines)
	// 14: concatenated value, 15: fmt.Sprintf, 18: context.Background with ctx in
	// scope. Not flagged: placeholders (16), literals (17), the ignored line
	// (20), a closure without ctx (21), main (24).
	want := []string{"background-context:18", "sql-concat:14", "sql-concat:15"}
	if strings.Join(lines, " ") != strings.Join(want, " ") {
		t.Fatalf("findings %v, want %v", lines, want)
	}
}

func TestFmtCheckListsUnformattedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("ok.go", []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("bad.go", []byte("package p\nfunc  f( ){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdFmt([]string{"--check"}); err == nil || !strings.Contains(err.Error(), "1 file") {
		t.Fatalf("--check must fail on bad.go: %v", err)
	}
	if err := cmdFmt(nil); err != nil {
		t.Fatal(err)
	}
	if err := cmdFmt([]string{"--check"}); err != nil {
		t.Fatalf("after graft fmt nothing is left: %v", err)
	}
}
