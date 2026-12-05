package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
)

func sampleReport() graft.Report {
	return graft.Report{
		App: graft.Info{Name: "shop"},
		Graph: []string{
			"*config.Config: ",
			"*db.DB: *config.Config, *slog.Logger",
			"*main.Orders: *db.DB, func(string, int) error, map[string][]int",
			"*web.Server: *main.Orders",
			"*main.Unrelated: *config.Config",
		},
		Startup: []string{"*db.DB", "*web.Server", "web.OnStart[0]"},
	}
}

func TestSplitTypes(t *testing.T) {
	got := splitTypes("*db.DB, func(string, int) error, map[string][]int, db.Repository[main.Note,int64]")
	want := []string{"*db.DB", "func(string, int) error", "map[string][]int", "db.Repository[main.Note,int64]"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q", got)
	}
	if len(splitTypes("")) != 0 {
		t.Fatal("no deps")
	}
}

func TestGraphNodesAndFocus(t *testing.T) {
	nodes := graphNodes(sampleReport())
	byType := map[string]graphNode{}
	for _, n := range nodes {
		byType[n.Type] = n
	}
	if n := byType["*db.DB"]; !n.Lifecycle || !n.Provided || len(n.Deps) != 2 {
		t.Fatalf("%+v", n)
	}
	if n, ok := byType["*slog.Logger"]; !ok || n.Provided {
		t.Fatalf("a dependency nothing provides is a node of its own: %+v", n)
	}
	if n := byType["*main.Orders"]; len(n.Deps) != 3 || n.Deps[1] != "func(string, int) error" {
		t.Fatalf("%+v", n)
	}

	focused := focusGraph(nodes, "Orders")
	var kept []string
	for _, n := range focused {
		kept = append(kept, n.Type)
	}
	got := strings.Join(kept, ",")
	for _, want := range []string{"*main.Orders", "*db.DB", "*config.Config", "*web.Server", "*slog.Logger"} {
		if !strings.Contains(got, want) {
			t.Errorf("focus keeps %s (dependency or dependent): %s", want, got)
		}
	}
	if strings.Contains(got, "Unrelated") {
		t.Fatalf("focus drops unrelated components: %s", got)
	}
	if len(focusGraph(nodes, "Nothing")) != 0 {
		t.Fatal("no match")
	}
}

func TestWriteGraphFormats(t *testing.T) {
	nodes := graphNodes(sampleReport())
	render := func(f string) string {
		var b bytes.Buffer
		if err := writeGraph(&b, f, "shop", nodes); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	dot := render("dot")
	for _, want := range []string{`digraph "shop"`, `"*web.Server" -> "*main.Orders";`, `"*db.DB" [style="bold,filled"`, `"*slog.Logger" [style=dashed]`} {
		if !strings.Contains(dot, want) {
			t.Errorf("dot lacks %s:\n%s", want, dot)
		}
	}
	mm := render("mermaid")
	if !strings.HasPrefix(mm, "flowchart LR") || !strings.Contains(mm, `["*main.Orders"]`) || !strings.Contains(mm, "class ") || strings.Count(mm, "-->") != 7 {
		t.Errorf("mermaid:\n%s", mm)
	}
	var doc struct {
		App   string      `json:"app"`
		Nodes []graphNode `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(render("json")), &doc); err != nil || doc.App != "shop" || len(doc.Nodes) != len(nodes) {
		t.Fatalf("json: %v %+v", err, doc)
	}
	text := render("text")
	if !strings.Contains(text, "5 components") || !strings.Contains(text, "* *db.DB") || strings.Contains(text, "*slog.Logger  ") {
		t.Errorf("text:\n%s", text)
	}
}

func TestGraphCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an application")
	}
	app := "../../bench/minimal"
	out, err := stdio(t, "", func() error { return cmdGraph([]string{app}) })
	if err != nil || !strings.Contains(out, "*web.Server") || !strings.Contains(out, "components") {
		t.Fatalf("%v\n%s", err, out)
	}
	file := filepath.Join(t.TempDir(), "graph.dot")
	if _, err := stdio(t, "", func() error {
		return cmdGraph([]string{app, "--format", "dot", "--focus", "web.Server", "--out", file})
	}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	if !strings.HasPrefix(string(b), "digraph") || !strings.Contains(string(b), "*web.Server") {
		t.Fatalf("%s", b)
	}
	if _, err := stdio(t, "", func() error { return cmdGraph([]string{app, "--focus", "NoSuchType"}) }); err == nil {
		t.Fatal("a focus that matches nothing is an error")
	}
	if _, err := stdio(t, "", func() error { return cmdGraph([]string{app, "--format", "png"}) }); err == nil {
		t.Fatal("unknown format")
	}
}
