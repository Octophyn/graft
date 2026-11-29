package graft

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type artifactMaker struct{}

func (artifactMaker) Artifacts() (map[string][]byte, error) {
	return map[string][]byte{"out.txt": []byte("hello")}, nil
}

func TestInspectReport(t *testing.T) {
	a, err := New(quiet, NewModule("m",
		Supply(&recorder{}),
		Provide(func(r *recorder) *dbc { return &dbc{r} }),
		Provide(func(*dbc) artifactMaker { return artifactMaker{} }),
	))
	if err != nil {
		t.Fatal(err)
	}
	r := a.Inspect()
	if len(r.Modules) != 1 || r.Modules[0] != "m" || len(r.Startup) != 1 || !strings.Contains(r.Startup[0], "dbc") ||
		len(r.Artifacts) != 1 || r.Artifacts[0] != "out.txt" {
		t.Fatalf("%+v", r)
	}
	found := false
	for _, g := range r.Graph {
		found = found || strings.HasPrefix(g, "*graft.dbc: *graft.recorder")
	}
	if !found {
		t.Fatalf("graph missing dbc <- recorder: %v", r.Graph)
	}
	if _, err := json.Marshal(r); err != nil {
		t.Fatal(err)
	}
	if a.State() != StateNew {
		t.Fatal("inspect must not start the app")
	}
}

func TestToolModeWritesArtifactsWithoutStarting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	t.Setenv(EnvBuildDocs, dir)
	a, _ := New(quiet, NewModule("m", Provide(func() artifactMaker { return artifactMaker{} })))
	done, err := a.toolMode()
	if !done || err != nil {
		t.Fatalf("%v %v", done, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out.txt")); string(b) != "hello" {
		t.Fatalf("%q", b)
	}
	if a.State() != StateNew {
		t.Fatal("tool mode must not start the app")
	}

	// An app with nothing to describe fails loudly instead of writing nothing.
	b, _ := New(quiet, NewModule("m"))
	if done, err := b.toolMode(); !done || err == nil {
		t.Fatalf("want an error, got %v %v", done, err)
	}
	t.Setenv(EnvBuildDocs, "")
	if done, _ := b.toolMode(); done {
		t.Fatal("no env: normal run")
	}
	_ = context.Background
}
