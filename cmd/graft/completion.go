package main

import (
	"fmt"
	"sort"
	"strings"
)

// commandTree is every top-level command with its subcommands, for shell
// completion. A test keeps it in step with main's dispatch.
var commandTree = map[string][]string{
	"new": nil, "run": nil, "build": nil, "check": nil, "test": nil, "fmt": nil, "vet": nil,
	"lint": nil, "vuln": nil, "routes": nil, "health": nil, "diagnose": nil, "version": nil, "doctor": nil,
	"generate": nil, "dev": nil, "upgrade": nil, "tool": nil, "ops": nil, "help": nil,
	"console": nil, "call": nil, "sbom": nil, "graph": nil, "mock": nil,
	"config":     {"validate", "show", "explain", "secrets"},
	"docs":       {"build", "diff", "account"},
	"export":     {"openapi", "asyncapi"},
	"api":        {"snapshot", "check", "diff", "unpromised", "lint"},
	"migrate":    {"new", "lint", "up", "down", "redo", "status", "check", "resolve", "accept-schema", "help"},
	"jobs":       {"stats", "dead", "get", "retry", "delete", "batches", "batch", "cancel-batch", "retry-batch"},
	"outbox":     {"status", "parked", "replay", "delete"},
	"messaging":  {"dlq"},
	"cache":      {"invalidate", "delete-key"},
	"tenants":    {"migrate", "status"},
	"db":         {"seed", "schema", "dsn", "query", "shell", "check", "gen"},
	"logs":       {"level"},
	"arch":       {"check", "graph", "init"},
	"secret":     {"new"},
	"password":   {"hash", "verify"},
	"security":   {"check"},
	"services":   {"up", "down", "status"},
	"licenses":   {"check"},
	"bench":      {"save", "compare"},
	"completion": {"bash", "zsh", "fish"},
}

const completionUsage = `graft completion bash|zsh|fish
  Print a completion script for the shell. Load it with, for example:
    bash:  source <(graft completion bash)        (or save it in /etc/bash_completion.d)
    zsh:   source <(graft completion zsh)         (in ~/.zshrc)
    fish:  graft completion fish > ~/.config/fish/completions/graft.fish`

func cmdCompletion(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: %s", completionUsage)
	}
	s, err := completionScript(args[0])
	if err != nil {
		return err
	}
	fmt.Print(s)
	return nil
}

func completionScript(shell string) (string, error) {
	var top []string
	for c := range commandTree {
		top = append(top, c)
	}
	sort.Strings(top)
	var b strings.Builder
	switch shell {
	case "bash", "zsh":
		if shell == "zsh" {
			b.WriteString("autoload -U +X bashcompinit && bashcompinit\n")
		}
		b.WriteString("_graft() {\n  local cur=${COMP_WORDS[COMP_CWORD]}\n")
		fmt.Fprintf(&b, "  if [ \"$COMP_CWORD\" -eq 1 ]; then COMPREPLY=($(compgen -W %q -- \"$cur\")); return; fi\n", strings.Join(top, " "))
		b.WriteString("  if [ \"$COMP_CWORD\" -eq 2 ]; then\n    case ${COMP_WORDS[1]} in\n")
		for _, c := range top {
			if subs := commandTree[c]; len(subs) > 0 {
				fmt.Fprintf(&b, "      %s) COMPREPLY=($(compgen -W %q -- \"$cur\")); return;;\n", c, strings.Join(subs, " "))
			}
		}
		b.WriteString("    esac\n  fi\n  COMPREPLY=($(compgen -f -- \"$cur\"))\n}\ncomplete -F _graft graft\n")
	case "fish":
		b.WriteString("complete -c graft -f\n")
		fmt.Fprintf(&b, "complete -c graft -n __fish_use_subcommand -a %q\n", strings.Join(top, " "))
		for _, c := range top {
			if subs := commandTree[c]; len(subs) > 0 {
				fmt.Fprintf(&b, "complete -c graft -n '__fish_seen_subcommand_from %s' -a %q\n", c, strings.Join(subs, " "))
			}
		}
	default:
		return "", fmt.Errorf("usage: %s", completionUsage)
	}
	return b.String(), nil
}
