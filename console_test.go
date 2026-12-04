package graft

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
)

type echoTool struct{}

func (echoTool) RunTool(_ context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "echo" {
		return false, nil
	}
	if len(args) > 0 && args[0] == "fail" {
		return true, fmt.Errorf("failed on purpose")
	}
	fmt.Fprintln(out, strings.Join(args, " "))
	return true, nil
}

func TestConsoleRunsEachLine(t *testing.T) {
	a, err := New(quiet, Name("c"), NewModule("m", Supply(echoTool{})))
	if err != nil {
		t.Fatal(err)
	}
	if r := a.Inspect(); r.ConfigDir != "." {
		t.Fatalf("config dir %q", r.ConfigDir)
	}
	var out, prompt bytes.Buffer
	in := strings.NewReader("echo one two\n\n  \necho fail\nnope\nhelp\necho three\nexit\necho never\n")
	if err := a.console(in, &out, &prompt); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "one two\n") || !strings.Contains(got, "three\n") || strings.Contains(got, "never") || !strings.Contains(got, "exit (or Ctrl-D)") {
		t.Fatalf("output:\n%s", got)
	}
	p := prompt.String()
	if !strings.Contains(p, "error: failed on purpose") || !strings.Contains(p, `handles the tool command "nope"`) || !strings.Contains(p, "c console") {
		t.Fatalf("prompt stream:\n%s", p)
	}
	// End of input ends the console as exit does.
	if err := a.console(strings.NewReader("echo last"), &out, &prompt); err != nil {
		t.Fatal(err)
	}
}
