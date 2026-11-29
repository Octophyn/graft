package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeMigs(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func lintDir(t *testing.T, files map[string]string) []migFinding {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "migrations")
	writeMigs(t, dir, files)
	f, found, err := scanMigrations(dir)
	if err != nil {
		t.Fatal(err)
	}
	return lintMigrations(f, found)
}

func hasFinding(found []migFinding, level, substr string) bool {
	for _, f := range found {
		if f.level == level && strings.Contains(f.file+" "+f.msg, substr) {
			return true
		}
	}
	return false
}

func TestMigrateLint(t *testing.T) {
	good := map[string]string{"001_a.up.sql": "CREATE TABLE a (id INT);", "001_a.down.sql": "DROP TABLE a;", "002_b.up.sql": "CREATE TABLE b (id INT);", "002_b.down.sql": "DROP TABLE b;"}
	if f := lintDir(t, good); len(f) != 0 {
		t.Fatalf("a clean set has no findings: %+v", f)
	}
	f := lintDir(t, map[string]string{
		"001_a.up.sql":       "CREATE TABLE a (id INT);",
		"003_c.down.sql":     "x",
		"004_d.up.sql":       "ALTER TABLE a DROP COLUMN x;",
		"004_d.down.sql":     "",
		"005_e.up.sql":       "-- graft:no-transactions\nSELECT 1;",
		"005_e.down.sql":     "SELECT 1;",
		"create_f.up.sql":    "x",
		"006_empty.up.sql":   "  \n",
		"006_empty.down.sql": "x",
		"notes.txt":          "ignored",
	})
	for _, want := range [][2]string{
		{"warning", "001_a.up.sql has no .down.sql"},
		{"error", "003_c.down.sql has no matching .up.sql"},
		{"warning", "DROP COLUMN"},
		{"warning", "004_d.down.sql is empty"},
		{"error", `unknown directive "graft:no-transactions"`},
		{"error", "create_f.up.sql must be named"},
		{"error", "006_empty.up.sql is empty"},
		{"warning", "expected version 2"},
	} {
		if !hasFinding(f, want[0], want[1]) {
			t.Errorf("missing %v in %+v", want, f)
		}
	}
	if hasFinding(f, "error", "notes.txt") {
		t.Error("non-sql files are not migrations")
	}
	if !hasFinding(lintDir(t, map[string]string{"001_a.up.sql": "x", "001_b.up.sql": "x"}), "error", `already has the name "a"`) {
		t.Error("one version, two names")
	}
}

func TestMigrateNew(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db", "migrations")
	if err := migrateNew([]string{"Add User Emails!", "--dir", dir}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"001_add_user_emails.up.sql", "001_add_user_emails.down.sql"} {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err != nil || !strings.HasPrefix(string(b), "-- "+strings.TrimSuffix(n, ".sql")) {
			t.Fatalf("%s: %v %q", n, err, b)
		}
	}
	if err := migrateNew([]string{"second", "--dir", dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "002_second.up.sql")); err != nil {
		t.Fatal("numbering continues:", err)
	}
	if err := migrateNew([]string{"!!!", "--dir", dir}); err == nil {
		t.Fatal("a name with nothing usable is refused")
	}
	if err := migrateNew([]string{"x", "--timestamp", "--dir", dir}); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	var stamped bool
	for _, e := range ents {
		stamped = stamped || regexpTimestamp(e.Name())
	}
	if !stamped {
		t.Fatalf("--timestamp names the file with a UTC timestamp: %v", ents)
	}
	// a project that uses timestamps keeps using them; wide existing numbers keep their width
	if v, w := nextVersion(map[int64]*migFile{20260101000000: {version: 20260101000000, width: 14}}, false, time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)); v != 20270102030405 || w != 14 {
		t.Fatalf("%d %d", v, w)
	}
	if v, w := nextVersion(map[int64]*migFile{9: {version: 9, width: 4}}, false, time.Now()); v != 10 || w != 4 {
		t.Fatalf("%d %d", v, w)
	}
}

func regexpTimestamp(name string) bool {
	return len(name) > 15 && strings.Trim(name[:14], "0123456789") == "" && name[14] == '_'
}

func TestMigrateRunForwardsToTheApplication(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "app.sh")
	out := filepath.Join(t.TempDir(), "env.txt")
	script := "#!/bin/sh\necho \"$GRAFT_TOOL|$GRAFT_PROFILE\" > " + out + "\nexit ${FAKE_EXIT:-0}\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := migrateRun([]string{"down", "2", "--yes", "--bin", bin, "--profile", "prod", "--datasource=reporting"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); strings.TrimSpace(string(b)) != "migrate down 2 --yes --datasource=reporting|prod" {
		t.Fatalf("the CLI's own flags are taken out and the rest forwarded: %q", b)
	}
	t.Setenv("FAKE_EXIT", "3")
	if err := migrateRun([]string{"check", "--bin", bin}); err == nil {
		t.Fatal("the binary's exit status is the command's")
	} else if e, ok := err.(exitError); !ok || int(e) != 3 {
		t.Fatalf("%v", err)
	}
	if err := cmdMigrate([]string{"frobnicate"}); err == nil {
		t.Fatal("unknown subcommand")
	}
}
