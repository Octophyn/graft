package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/Octophyn/graft"
)

const graphUsage = `graft graph [pkg] [--format text|dot|mermaid|json] [--focus Type] [--out file] [--profile dev]
  Print the application's dependency graph: every component the container
  builds and what it is built from, as wired at startup (without starting it).
  dot is Graphviz (graft graph --format dot | dot -Tsvg > graph.svg), mermaid
  renders in GitHub and most Markdown viewers. --focus keeps the components
  whose type contains the text, with everything they depend on and everything
  that depends on them. Lifecycle components (started and stopped by the app)
  are marked.`

// graphNode is one component of the dependency graph.
type graphNode struct {
	Type      string   `json:"type"`
	Deps      []string `json:"deps"`
	Lifecycle bool     `json:"lifecycle,omitempty"`
	Provided  bool     `json:"provided"` // false: a dependency nothing in the graph provides (supplied by the framework)
}

func cmdGraph(args []string) error {
	pos, flags, err := parseArgs(args, "format", "focus", "out", "profile")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", graphUsage)
	}
	format := valueOr(flags["format"], "text")
	switch format {
	case "text", "dot", "mermaid", "json":
	default:
		return fmt.Errorf("--format is text, dot, mermaid or json")
	}
	pkg := "."
	if len(pos) == 1 {
		pkg = pos[0]
	}
	rep, _, err := inspectApp(pkg, valueOr(flags["profile"], "dev"), false)
	if err != nil {
		return err
	}
	nodes := graphNodes(rep)
	if f := flags["focus"]; f != "" {
		if nodes = focusGraph(nodes, f); len(nodes) == 0 {
			return fmt.Errorf("no component type contains %q", f)
		}
	}
	var out io.Writer = os.Stdout
	if p := flags["out"]; p != "" && p != "-" {
		fh, err := os.Create(p)
		if err != nil {
			return err
		}
		defer fh.Close()
		out = fh
	}
	return writeGraph(out, format, rep.App.Name, nodes)
}

// graphNodes reads the report's "type: dep, dep" lines into nodes, adding a
// node for each dependency no provider in the graph builds.
func graphNodes(rep graft.Report) []graphNode {
	life := map[string]bool{}
	for _, s := range rep.Startup {
		life[s] = true
	}
	byType := map[string]*graphNode{}
	var order []string
	add := func(typ string) *graphNode {
		if n, ok := byType[typ]; ok {
			return n
		}
		n := &graphNode{Type: typ, Deps: []string{}, Lifecycle: life[typ]}
		byType[typ] = n
		order = append(order, typ)
		return n
	}
	for _, line := range rep.Graph {
		typ, deps, _ := strings.Cut(line, ": ")
		n := add(typ)
		n.Provided = true
		n.Deps = splitTypes(deps)
	}
	for _, typ := range append([]string(nil), order...) {
		for _, d := range byType[typ].Deps {
			add(d)
		}
	}
	out := make([]graphNode, len(order))
	for i, t := range order {
		out[i] = *byType[t]
	}
	return out
}

// splitTypes splits "a, func(b, c), map[d]e" at the top-level ", " only.
func splitTypes(s string) []string {
	out := []string{}
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 && i+1 < len(s) && s[i+1] == ' ' {
				out = append(out, s[start:i])
				start = i + 2
			}
		}
	}
	if rest := strings.TrimSpace(s[start:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

// focusGraph keeps the nodes whose type contains f, their dependencies and
// their dependents (transitively), with edges among the kept nodes only.
func focusGraph(nodes []graphNode, f string) []graphNode {
	deps := map[string][]string{}
	users := map[string][]string{}
	for _, n := range nodes {
		deps[n.Type] = n.Deps
		for _, d := range n.Deps {
			users[d] = append(users[d], n.Type)
		}
	}
	keep := map[string]bool{}
	var walk func(t string, next map[string][]string, seen map[string]bool)
	walk = func(t string, next map[string][]string, seen map[string]bool) {
		if seen[t] {
			return
		}
		seen[t] = true
		keep[t] = true
		for _, x := range next[t] {
			walk(x, next, seen)
		}
	}
	for _, n := range nodes {
		if strings.Contains(n.Type, f) {
			walk(n.Type, deps, map[string]bool{})
			walk(n.Type, users, map[string]bool{})
		}
	}
	var out []graphNode
	for _, n := range nodes {
		if !keep[n.Type] {
			continue
		}
		var kept []string
		for _, d := range n.Deps {
			if keep[d] {
				kept = append(kept, d)
			}
		}
		n.Deps = append([]string{}, kept...)
		out = append(out, n)
	}
	return out
}

func writeGraph(w io.Writer, format, app string, nodes []graphNode) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"app": app, "nodes": nodes})
	case "dot":
		fmt.Fprintf(w, "digraph %q {\n  rankdir=LR;\n  node [shape=box, fontname=\"Helvetica\"];\n", app)
		for _, n := range nodes {
			attrs := ""
			switch {
			case n.Lifecycle:
				attrs = " [style=\"bold,filled\", fillcolor=\"#e8f0fe\"]"
			case !n.Provided:
				attrs = " [style=dashed]"
			}
			fmt.Fprintf(w, "  %q%s;\n", n.Type, attrs)
		}
		for _, n := range nodes {
			for _, d := range n.Deps {
				fmt.Fprintf(w, "  %q -> %q;\n", n.Type, d)
			}
		}
		fmt.Fprintln(w, "}")
	case "mermaid":
		id := map[string]string{}
		for i, n := range nodes {
			id[n.Type] = fmt.Sprintf("n%d", i)
		}
		fmt.Fprintln(w, "flowchart LR")
		for _, n := range nodes {
			fmt.Fprintf(w, "  %s[\"%s\"]\n", id[n.Type], mermaidText(n.Type))
		}
		for _, n := range nodes {
			for _, d := range n.Deps {
				fmt.Fprintf(w, "  %s --> %s\n", id[n.Type], id[d])
			}
		}
		var life []string
		for _, n := range nodes {
			if n.Lifecycle {
				life = append(life, id[n.Type])
			}
		}
		if len(life) > 0 {
			fmt.Fprintln(w, "  classDef lifecycle stroke-width:3px")
			fmt.Fprintf(w, "  class %s lifecycle\n", strings.Join(life, ","))
		}
	default:
		provided := 0
		for _, n := range nodes {
			if n.Provided {
				provided++
			}
		}
		fmt.Fprintf(w, "%s: %d components (* = lifecycle: started and stopped by the app)\n\n", app, provided)
		sorted := append([]graphNode(nil), nodes...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Type < sorted[j].Type })
		for _, n := range sorted {
			if !n.Provided {
				continue
			}
			mark := " "
			if n.Lifecycle {
				mark = "*"
			}
			deps := strings.Join(n.Deps, ", ")
			if deps == "" {
				deps = "-"
			}
			fmt.Fprintf(w, "%s %-44s <- %s\n", mark, n.Type, deps)
		}
	}
	return nil
}

// mermaidText escapes a label for a quoted Mermaid node.
func mermaidText(s string) string {
	return strings.NewReplacer(`"`, "#quot;", "<", "#lt;", ">", "#gt;").Replace(s)
}
