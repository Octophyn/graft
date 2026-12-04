package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"debug/buildinfo"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---- graft sbom

const sbomUsage = `graft sbom [binary] [--pkg dir] [--out file]
  Write a CycloneDX 1.5 JSON software bill of materials: the main module and
  every module linked into the binary, with versions, package URLs and
  go.sum hashes, read from the build information Go embeds in every binary.
  Without a binary, the main package (--pkg, default .) is built first, the
  way graft build builds it. Default output: standard output.`

func cmdSBOM(args []string) error {
	pos, flags, err := parseArgs(args, "pkg", "out")
	if err != nil || len(pos) > 1 {
		return fmt.Errorf("usage: %s", sbomUsage)
	}
	bin := ""
	if len(pos) == 1 {
		bin = pos[0]
	} else {
		tmp, err := os.MkdirTemp("", "graft-sbom-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		bin = filepath.Join(tmp, "app")
		pkg := flags["pkg"]
		if pkg == "" {
			pkg = "."
		}
		if err := goCmd([]string{"CGO_ENABLED=0"}, "build", "-trimpath", "-o", bin, pkg); err != nil {
			return err
		}
	}
	bi, err := buildinfo.ReadFile(bin)
	if err != nil {
		return fmt.Errorf("%s: %w (is it a Go binary?)", bin, err)
	}
	doc, err := sbomFor(bi)
	if err != nil {
		return err
	}
	data, _ := json.MarshalIndent(doc, "", "  ")
	data = append(data, '\n')
	if out := flags["out"]; out != "" {
		return os.WriteFile(out, data, 0o644)
	}
	_, err = os.Stdout.Write(data)
	return err
}

type cdxComponent struct {
	Type    string    `json:"type"`
	BOMRef  string    `json:"bom-ref"`
	Name    string    `json:"name"`
	Version string    `json:"version,omitempty"`
	PURL    string    `json:"purl"`
	Hashes  []cdxHash `json:"hashes,omitempty"`
}

type cdxHash struct {
	Alg     string `json:"alg"`
	Content string `json:"content"`
}

func sbomFor(bi *buildinfo.BuildInfo) (map[string]any, error) {
	serial := make([]byte, 16)
	if _, err := rand.Read(serial); err != nil {
		return nil, err
	}
	serial[6] = serial[6]&0x0f | 0x40
	serial[8] = serial[8]&0x3f | 0x80
	h := hex.EncodeToString(serial)
	comp := func(path, version, sum string) cdxComponent {
		if version == "(devel)" { // a local build or a directory replacement: no version
			version = ""
		}
		purl := "pkg:golang/" + path
		if version != "" {
			purl += "@" + version
		}
		c := cdxComponent{Type: "library", BOMRef: purl, Name: path, Version: version, PURL: purl}
		// An h1: sum is base64 SHA-256 (of the module's file list).
		if b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sum, "h1:")); err == nil && strings.HasPrefix(sum, "h1:") && len(b) == 32 {
			c.Hashes = []cdxHash{{Alg: "SHA-256", Content: hex.EncodeToString(b)}}
		}
		return c
	}
	main := comp(bi.Main.Path, bi.Main.Version, bi.Main.Sum)
	main.Type = "application"
	var comps []cdxComponent
	var refs []string
	for _, d := range bi.Deps {
		// A replaced module keeps its path; the version and files are the
		// replacement's (none for a local directory).
		version, sum := d.Version, d.Sum
		if r := d.Replace; r != nil {
			version, sum = r.Version, r.Sum
		}
		c := comp(d.Path, version, sum)
		comps = append(comps, c)
		refs = append(refs, c.BOMRef)
	}
	var props []map[string]string
	props = append(props, map[string]string{"name": "go:version", "value": bi.GoVersion})
	for _, s := range bi.Settings {
		switch s.Key {
		case "GOOS", "GOARCH", "CGO_ENABLED", "-trimpath", "vcs.revision", "vcs.time", "vcs.modified":
			props = append(props, map[string]string{"name": "go:build:" + s.Key, "value": s.Value})
		}
	}
	return map[string]any{
		"bomFormat":    "CycloneDX",
		"specVersion":  "1.5",
		"serialNumber": fmt.Sprintf("urn:uuid:%s-%s-%s-%s-%s", h[:8], h[8:12], h[12:16], h[16:20], h[20:]),
		"version":      1,
		"metadata": map[string]any{
			"timestamp":  time.Now().UTC().Format(time.RFC3339),
			"tools":      map[string]any{"components": []map[string]string{{"type": "application", "name": "graft"}}},
			"component":  main,
			"properties": props,
		},
		"components":   comps,
		"dependencies": []map[string]any{{"ref": main.BOMRef, "dependsOn": refs}},
	}, nil
}

// ---- graft licenses

const licensesUsage = `graft licenses [check] [packages] [--deny list] [--json]
  The license of every module the application links (the modules of the
  packages it builds, test-only dependencies excluded), read from each
  module's LICENSE file. check exits 1 when a module's license is on the deny
  list (default AGPL-3.0,GPL-2.0,GPL-3.0,SSPL-1.0) or cannot be recognised.
  --deny takes a comma-separated list of the identifiers shown ("none" for none).`

type moduleLicense struct {
	Module  string `json:"module"`
	Version string `json:"version,omitempty"`
	License string `json:"license"`
	File    string `json:"file,omitempty"`
}

func cmdLicenses(args []string) error {
	check := len(args) > 0 && args[0] == "check"
	if check {
		args = args[1:]
	}
	asJSON := hasBool(args, "json")
	pos, flags, err := parseArgs(stripBool(args, "json"), "deny")
	if err != nil {
		return fmt.Errorf("%w\n%s", err, licensesUsage)
	}
	if len(pos) == 0 {
		pos = []string{"./..."}
	}
	mods, err := linkedModules(pos)
	if err != nil {
		return err
	}
	deny := map[string]bool{}
	list := flags["deny"]
	if list == "" {
		list = "AGPL-3.0,GPL-2.0,GPL-3.0,SSPL-1.0"
	}
	if list != "none" {
		for _, d := range strings.Split(list, ",") {
			deny[strings.TrimSpace(d)] = true
		}
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(mods); err != nil {
			return err
		}
	} else {
		w := 6
		for _, m := range mods {
			w = max(w, len(m.Module))
		}
		fmt.Printf("%-*s %-12s %s\n", w, "MODULE", "LICENSE", "VERSION")
		for _, m := range mods {
			fmt.Printf("%-*s %-12s %s\n", w, m.Module, m.License, m.Version)
		}
	}
	if !check {
		return nil
	}
	bad := 0
	for _, m := range mods {
		switch {
		case deny[m.License]:
			fmt.Fprintf(os.Stderr, "denied: %s is %s\n", m.Module, m.License)
			bad++
		case m.License == "UNKNOWN" || m.License == "NONE":
			fmt.Fprintf(os.Stderr, "unrecognised: %s (%s); read its license and decide\n", m.Module, map[bool]string{true: "no LICENSE file", false: m.File}[m.File == ""])
			bad++
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d module(s) failed the license check", bad)
	}
	fmt.Fprintln(os.Stderr, "licenses: ok")
	return nil
}

// linkedModules lists the modules of the non-test dependencies of pkgs,
// excluding the main module(s) and the standard library.
func linkedModules(pkgs []string) ([]moduleLicense, error) {
	cmd := exec.Command("go", append([]string{"list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{with .Replace}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}{{end}}"}, pkgs...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	seen := map[string]bool{}
	var mods []moduleLicense
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) < 3 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		version, dir := f[1], f[2]
		if len(f) == 5 { // replaced: the replacement's files are what is linked
			version, dir = f[3], f[4]
		}
		lic, file := detectLicense(dir)
		mods = append(mods, moduleLicense{Module: f[0], Version: version, License: lic, File: file})
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].Module < mods[j].Module })
	return mods, nil
}

// detectLicense recognises the common open-source licenses by their text.
func detectLicense(dir string) (id, file string) {
	if dir == "" {
		return "NONE", ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "NONE", ""
	}
	for _, e := range entries {
		n := strings.ToUpper(e.Name())
		if e.IsDir() || !(strings.HasPrefix(n, "LICENSE") || strings.HasPrefix(n, "LICENCE") || strings.HasPrefix(n, "COPYING")) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		return classifyLicense(string(data)), e.Name()
	}
	return "NONE", ""
}

func classifyLicense(text string) string {
	t := strings.Join(strings.Fields(text), " ")
	has := func(s string) bool { return strings.Contains(t, s) }
	switch {
	case has("GNU AFFERO GENERAL PUBLIC LICENSE"):
		return "AGPL-3.0"
	case has("GNU LESSER GENERAL PUBLIC LICENSE"):
		if has("Version 2.1") {
			return "LGPL-2.1"
		}
		return "LGPL-3.0"
	case has("GNU GENERAL PUBLIC LICENSE"):
		if has("Version 2,") || has("Version 2 ") {
			return "GPL-2.0"
		}
		return "GPL-3.0"
	case has("Server Side Public License"):
		return "SSPL-1.0"
	case has("Mozilla Public License Version 2.0") || has("Mozilla Public License, version 2.0"):
		return "MPL-2.0"
	case has("Apache License") && has("Version 2.0"):
		return "Apache-2.0"
	case has("Permission is hereby granted, free of charge"):
		return "MIT"
	case has("Redistribution and use in source and binary forms"):
		if has("Neither the name") || has("names of its contributors") {
			return "BSD-3-Clause"
		}
		return "BSD-2-Clause"
	case has("Permission to use, copy, modify, and/or distribute this software") || has("ISC License"):
		return "ISC"
	case has("This is free and unencumbered software released into the public domain"):
		return "Unlicense"
	case has("Eclipse Public License"):
		return "EPL-2.0"
	case has("Creative Commons") && has("CC0"):
		return "CC0-1.0"
	}
	return "UNKNOWN"
}
