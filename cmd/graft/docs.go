package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func cmdDocs(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: graft docs build|diff|account ...")
	}
	switch args[0] {
	case "build":
		return docsBuild(args[1:])
	case "diff":
		return docsDiff(args[1:])
	case "account":
		return docsAccount(args[1:])
	}
	return fmt.Errorf("unknown docs command %q (want build, diff or account)", args[0])
}

func docsDiff(args []string) error {
	pos, flags, err := parseArgs(args, "fail-on", "format")
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: graft docs diff <old.json> <new.json> [--fail-on breaking|warning|none] [--format text|json]")
	}
	failOn := flags["fail-on"]
	if failOn == "" {
		failOn = "breaking"
	}
	if failOn != "breaking" && failOn != "warning" && failOn != "none" {
		return fmt.Errorf("--fail-on must be breaking, warning or none")
	}
	oldD, err := loadDescriptor(pos[0])
	if err != nil {
		return err
	}
	newD, err := loadDescriptor(pos[1])
	if err != nil {
		return err
	}
	changes := diffDescriptors(oldD, newD)

	counts := map[string]int{}
	for _, c := range changes {
		counts[c.Level]++
	}
	if flags["format"] == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		type jc struct {
			Level string `json:"level"`
			Where string `json:"where"`
			What  string `json:"what"`
		}
		out := make([]jc, len(changes))
		for i, c := range changes {
			out[i] = jc{c.Level, c.Where, c.What}
		}
		if err := enc.Encode(map[string]any{"breaking": counts["breaking"], "warning": counts["warning"], "info": counts["info"], "changes": out}); err != nil {
			return err
		}
	} else {
		printChanges(changes, counts)
	}
	if failed(counts, failOn) {
		return exitError(1)
	}
	return nil
}

func failed(counts map[string]int, failOn string) bool {
	switch failOn {
	case "breaking":
		return counts["breaking"] > 0
	case "warning":
		return counts["breaking"]+counts["warning"] > 0
	}
	return false
}

func printChanges(changes []Change, counts map[string]int) {
	if len(changes) == 0 {
		fmt.Println("No API changes.")
		return
	}
	last := ""
	for _, c := range changes {
		if c.Level != last {
			fmt.Printf("\n%s\n", strings.ToUpper(c.Level))
			last = c.Level
		}
		fmt.Printf("  %-34s %s\n", c.Where, c.What)
	}
	fmt.Printf("\n%d breaking, %d warning, %d info\n", counts["breaking"], counts["warning"], counts["info"])
}

func loadDescriptor(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d map[string]any
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s := str(d["schema"]); !strings.HasPrefix(s, "graft.api/") {
		return nil, fmt.Errorf("%s: not a Graft API descriptor (schema %q)", path, s)
	}
	return d, nil
}

// docsAccount implements `graft docs account <username>`: it reads a password
// from standard input and prints the "username:hash" entry for
// server.docs.secure.accounts. The hash is PBKDF2-SHA256, the format the
// security module uses; the password itself is never stored or printed.
func docsAccount(args []string) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") || strings.ContainsAny(args[0], ": \t") {
		return fmt.Errorf("usage: graft docs account <username>   (the password is read from standard input; the username may not contain ':' or spaces)")
	}
	pw, err := readPassword("Password for " + args[0])
	if err != nil {
		return err
	}
	hash, err := hashPassword(pw)
	if err != nil {
		return err
	}
	fmt.Printf("%s:%s\n", args[0], hash)
	fmt.Fprintln(os.Stderr, "Add it to server.docs.secure.accounts in your configuration.")
	return nil
}
