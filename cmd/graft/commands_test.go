package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The commands below are run end to end by make template-check (as a binary,
// so not counted in coverage); these tests drive them in process.

// stdio runs fn with stdin fed from in and returns what it wrote to stdout.
func stdio(t *testing.T, in string, fn func() error) (string, error) {
	t.Helper()
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	go func() { _, _ = io.WriteString(inW, in); _ = inW.Close() }()
	var out string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); b, _ := io.ReadAll(outR); out = string(b) }()
	err := fn()
	_ = outW.Close()
	wg.Wait()
	os.Stdin, os.Stdout = oldIn, oldOut
	return out, err
}

func TestCallCommand(t *testing.T) {
	var got struct {
		method, path, auth, ctype, custom, body string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.path, got.auth, got.ctype, got.custom, got.body = r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("X-Trace"), string(b)
		if r.URL.Path == "/missing" {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"status":"failure"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"id":1}}`)
	}))
	defer srv.Close()
	out, err := stdio(t, "", func() error {
		return cmdCall([]string{"post", "notes?x=1", "--url", srv.URL, "--data", `{"title":"a"}`, "-H", "X-Trace: abc", "--token", "tok"})
	})
	if err != nil || got.method != "POST" || got.path != "/notes?x=1" || got.auth != "Bearer tok" || got.ctype != "application/json" ||
		got.custom != "abc" || got.body != `{"title":"a"}` || !strings.Contains(out, "\n  \"status\": \"success\"") {
		t.Fatalf("%v %+v\n%s", err, got, out)
	}
	file := filepath.Join(t.TempDir(), "body.json")
	_ = os.WriteFile(file, []byte(`{"from":"file"}`), 0o600)
	if _, err := stdio(t, "", func() error { return cmdCall([]string{"PUT", "/x", "--url", srv.URL, "--data", "@" + file, "--raw"}) }); err != nil || got.body != `{"from":"file"}` {
		t.Fatalf("@file: %v %q", err, got.body)
	}
	if _, err := stdio(t, "from stdin", func() error { return cmdCall([]string{"PATCH", "/x", "--url", srv.URL, "--data", "-"}) }); err != nil || got.body != "from stdin" || got.ctype != "" {
		t.Fatalf("stdin, not JSON: %v %q %q", err, got.body, got.ctype)
	}
	_, err = stdio(t, "", func() error { return cmdCall([]string{"GET", "/missing", "--url", srv.URL}) })
	var code exitError
	if !errors.As(err, &code) || code != 1 {
		t.Fatalf("a 4xx exits 1: %v", err)
	}
	for _, bad := range [][]string{{"GET"}, {"GET", "/x", "--nope", "1"}, {"GET", "/x", "--timeout", "soon"}, {"GET", "/x", "-H", "no-colon"}, {"GET", "/x", "-H"}} {
		if _, err := stdio(t, "", func() error { return cmdCall(append(bad, "--url", srv.URL)) }); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestHealthAndLogsCommands(t *testing.T) {
	level := "info"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/readyz":
			_, _ = io.WriteString(w, `{"status":"UP"}`)
		case r.URL.Path == "/down":
			w.WriteHeader(503)
		case r.URL.Path == "/_graft/loggers" && r.Header.Get("Authorization") != "Bearer mgmt":
			w.WriteHeader(401)
		case r.URL.Path == "/_graft/loggers" && r.Method == http.MethodPut:
			var b struct{ Level string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			level = b.Level
			_, _ = io.WriteString(w, `{"level":"`+level+`"}`)
		case r.URL.Path == "/_graft/loggers":
			_, _ = io.WriteString(w, `{"level":"`+level+`"}`)
		}
	}))
	defer srv.Close()
	if out, err := stdio(t, "", func() error { return cmdHealth([]string{"--url", srv.URL}) }); err != nil || !strings.Contains(out, "200") {
		t.Fatalf("healthy: %v %s", err, out)
	}
	if _, err := stdio(t, "", func() error { return cmdHealth([]string{"--url", srv.URL, "--path", "/down", "--timeout", "2s"}) }); err == nil {
		t.Fatal("a 503 is unhealthy")
	}
	if _, err := stdio(t, "", func() error { return cmdHealth([]string{"--url", srv.URL, "--timeout", "x"}) }); err == nil {
		t.Fatal("bad timeout accepted")
	}
	t.Setenv("GRAFT_ACTUATOR_TOKEN", "mgmt")
	if out, err := stdio(t, "", func() error { return cmdLogs([]string{"level", "debug", "--url", srv.URL}) }); err != nil || level != "debug" || !strings.Contains(out, "debug") {
		t.Fatalf("set level: %v %q %s", err, level, out)
	}
	if out, err := stdio(t, "", func() error { return cmdLogs([]string{"level", "--url", srv.URL}) }); err != nil || !strings.Contains(out, "debug") {
		t.Fatalf("read level: %v %s", err, out)
	}
	if _, err := stdio(t, "", func() error { return cmdLogs([]string{"level", "--url", srv.URL, "--token", "wrong"}) }); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a refused token: %v", err)
	}
	if err := cmdLogs(nil); err == nil {
		t.Fatal("usage")
	}
}

func TestSecretPasswordAndDocsAccountCommands(t *testing.T) {
	out, err := stdio(t, "", func() error { return cmdSecret([]string{"new", "--bytes", "16", "--format", "hex"}) })
	if err != nil || len(strings.TrimSpace(out)) != 32 {
		t.Fatalf("%v %q", err, out)
	}
	for _, bad := range [][]string{nil, {"old"}, {"new", "--bytes", "8"}, {"new", "extra"}, {"new", "--format", "rot13"}} {
		if _, err := stdio(t, "", func() error { return cmdSecret(bad) }); err == nil {
			t.Errorf("secret %v accepted", bad)
		}
	}
	hash, err := stdio(t, "correct horse battery\n", func() error { return cmdPassword([]string{"hash"}) })
	hash = strings.TrimSpace(hash)
	if err != nil || !strings.HasPrefix(hash, "$pbkdf2-sha256$") {
		t.Fatalf("%v %q", err, hash)
	}
	if out, err := stdio(t, "correct horse battery\n", func() error { return cmdPassword([]string{"verify", hash}) }); err != nil || !strings.Contains(out, "match") {
		t.Fatalf("verify: %v %s", err, out)
	}
	if _, err := stdio(t, "wrong horse battery\n", func() error { return cmdPassword([]string{"verify", hash}) }); err == nil {
		t.Fatal("a wrong password verifies")
	}
	if _, err := stdio(t, "short\n", func() error { return cmdPassword([]string{"hash"}) }); err == nil {
		t.Fatal("a short password is refused")
	}
	if _, err := stdio(t, "", func() error { return cmdPassword([]string{"hash"}) }); err == nil {
		t.Fatal("no password on stdin is refused")
	}
	if err := cmdPassword([]string{"verify"}); err == nil {
		t.Fatal("verify needs a hash")
	}
	out, err = stdio(t, "docs password 123\n", func() error { return docsAccount([]string{"alice"}) })
	if err != nil || !strings.HasPrefix(out, "alice:$pbkdf2-sha256$") {
		t.Fatalf("docs account: %v %q", err, out)
	}
	if err := docsAccount([]string{"bad:name"}); err == nil {
		t.Fatal("a ':' in the user name is refused")
	}
}

func TestCompletionConfigSecretsAndVersionCommands(t *testing.T) {
	for _, sh := range []string{"bash", "zsh", "fish"} {
		if out, err := stdio(t, "", func() error { return cmdCompletion([]string{sh}) }); err != nil || !strings.Contains(out, "graft") {
			t.Errorf("%s: %v", sh, err)
		}
	}
	if err := cmdCompletion(nil); err == nil {
		t.Fatal("usage")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("database:\n  dsn: sqlite://dev\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte("database:\n  dsn: postgres://${awssm://prod/db#user}@db\nsecurity:\n  jwt:\n    secret: ${vault://secret/data/jwt#value}\n"), 0o600)
	out, err := stdio(t, "", func() error { return configSecrets([]string{"--dir", dir}) })
	if err != nil || !strings.Contains(out, "awssm://prod/db#user") || !strings.Contains(out, "security.jwt.secret") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return configSecrets([]string{"--dir", dir, "--profile", "dev"}) }); err != nil || !strings.Contains(out, "no secret references") {
		t.Fatalf("dev: %v %s", err, out)
	}
	if err := configSecrets([]string{"extra"}); err == nil {
		t.Fatal("usage")
	}
	if out, err := stdio(t, "", func() error { return cmdVersion(nil) }); err != nil || !strings.HasPrefix(out, "graft ") {
		t.Fatalf("version: %v %s", err, out)
	}
	if majorMinor("1.27.3") != "1.27" || majorMinor("x") != "x" {
		t.Fatal("majorMinor")
	}
	if exitError(3).Error() != "exit status 3" {
		t.Fatal("exitError")
	}
}

func TestToolArgsAndDatabaseShells(t *testing.T) {
	pkg, profile, rest, err := splitToolArgs([]string{"stats", "--profile=prod", "--pkg", "./cmd/app", "--limit", "5"})
	if err != nil || pkg != "./cmd/app" || profile != "prod" || strings.Join(rest, " ") != "stats --limit 5" {
		t.Fatalf("%q %q %q %v", pkg, profile, rest, err)
	}
	if _, _, _, err := splitToolArgs([]string{"--profile"}); err == nil {
		t.Fatal("a flag without a value")
	}
	client, args, env, err := shellCommand("mysql", "app:s3cret@tcp(db:3307)/shop?parseTime=true")
	if err != nil || client != "mysql" || strings.Join(args, " ") != "-h db -P 3307 -u app shop" || len(env) != 1 || env[0] != "MYSQL_PWD=s3cret" {
		t.Fatalf("mysql: %v %v %v %v", client, args, env, err)
	}
	if strings.Contains(strings.Join(args, " "), "s3cret") {
		t.Fatal("the password must never be on the command line")
	}
	if c, a, _, _ := shellCommand("pgx", "postgres://u@h/db"); c != "psql" || a[0] != "postgres://u@h/db" {
		t.Fatalf("pgx: %v %v", c, a)
	}
	if c, a, _, _ := shellCommand("sqlite", "file:/tmp/x.db?_pragma=busy_timeout(5000)"); c != "sqlite3" || a[0] != "/tmp/x.db" {
		t.Fatalf("sqlite: %v %v", c, a)
	}
	if _, _, _, err := shellCommand("oracle", "x"); err == nil {
		t.Fatal("an unknown driver")
	}
	if _, _, _, err := shellCommand("mysql", "no-at-sign"); err == nil {
		t.Fatal("an unreadable MySQL DSN")
	}
	if err := cmdTool(nil); err == nil {
		t.Fatal("graft tool needs a name")
	}
}

func TestServicesFromGoModAndArguments(t *testing.T) {
	mod := filepath.Join(t.TempDir(), "go.mod")
	_ = os.WriteFile(mod, []byte("module x\nrequire (\n\tgithub.com/jackc/pgx/v5 v5.13.0\n\tgithub.com/redis/go-redis/v9 v9.0.0\n\tgithub.com/lib/pq v1.0.0\n\tgithub.com/Octophyn/graft/messaging/nats v0.1.0\n)\n"), 0o600)
	if got := strings.Join(servicesFromGoMod(mod), ","); got != "postgres,redis,nats" {
		t.Fatalf("%s", got)
	}
	if servicesFromGoMod(filepath.Join(t.TempDir(), "none")) != nil {
		t.Fatal("no go.mod, no services")
	}
	if err := cmdServices(nil); err == nil {
		t.Fatal("usage")
	}
	if err := cmdServices([]string{"up", "oracle"}); err == nil || !strings.Contains(err.Error(), "oracle") {
		t.Fatalf("an unknown service is named (or no engine): %v", err)
	}
	for _, bad := range [][]string{nil, {"run"}, {"save", "--name", "../x"}, {"save", "--threshold", "lots"}, {"save", "--nope", "1"}} {
		if err := cmdBench(bad); err == nil {
			t.Errorf("bench %v accepted", bad)
		}
	}
	if err := cmdBench([]string{"compare", "--name", "never-saved"}); err == nil || !strings.Contains(err.Error(), "graft bench save") {
		t.Fatalf("compare without a saved run: %v", err)
	}
	if err := cmdSecurity(nil); err == nil {
		t.Fatal("security usage")
	}
	if err := cmdSBOM([]string{"a", "b"}); err == nil {
		t.Fatal("sbom takes one binary")
	}
	if err := cmdSBOM([]string{"/does/not/exist"}); err == nil {
		t.Fatal("sbom of a missing binary")
	}
}

func TestLicensesOfThisModule(t *testing.T) {
	out, err := stdio(t, "", func() error { return cmdLicenses([]string{"check", ".", "--json"}) })
	if err != nil {
		t.Fatalf("the CLI's own dependencies pass the default deny list: %v\n%s", err, out)
	}
	var mods []moduleLicense
	if json.Unmarshal([]byte(out), &mods) != nil || len(mods) == 0 {
		t.Fatalf("%s", out)
	}
	for _, m := range mods {
		if m.Module == "go.yaml.in/yaml/v3" && m.License == "UNKNOWN" {
			t.Fatalf("the YAML parser's license is recognised: %+v", m)
		}
	}
	if _, err := stdio(t, "", func() error { return cmdLicenses([]string{"check", ".", "--deny", "MIT,Apache-2.0,BSD-3-Clause"}) }); err == nil {
		t.Fatal("a deny list matching the dependencies fails the check")
	}
	if id, file := detectLicense(t.TempDir()); id != "NONE" || file != "" {
		t.Fatalf("no license file: %s %s", id, file)
	}
}

// The commands that build and inspect an application, against
// bench/minimal (web, actuator and one endpoint) in the workspace.
func TestAppCommandsOnAMinimalApp(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an application")
	}
	app := "../../bench/minimal"
	out, err := stdio(t, "", func() error { return cmdRoutes([]string{app, "--json"}) })
	if err != nil || !strings.Contains(out, `"/hello"`) {
		t.Fatalf("routes: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return cmdConfig([]string{"validate", app}) }); err != nil || !strings.Contains(out, "is valid") {
		t.Fatalf("config validate: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return cmdConfig([]string{"show", app, "--prefix", "server"}) }); err != nil || !strings.Contains(out, "server.port") || strings.Contains(out, "actuator.") {
		t.Fatalf("config show --prefix: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return cmdConfig([]string{"explain", "server.port", app}) }); err != nil || !strings.Contains(out, "set by: default") {
		t.Fatalf("config explain: %v\n%s", err, out)
	}
	if _, err := stdio(t, "", func() error { return cmdConfig([]string{"explain", "no.such.key", app}) }); err == nil {
		t.Fatal("explain of an unknown key")
	}
	if out, err := stdio(t, "", func() error { return cmdDoctor([]string{app, "--fail-on", "none"}) }); err != nil || !strings.Contains(out, "Checks") {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return cmdSecurity([]string{"check", app, "--offline", "--fail-on", "none"}) }); err != nil || !strings.Contains(out, "profile prod") {
		t.Fatalf("security check: %v\n%s", err, out)
	}
	if err := cmdConfig([]string{"nonsense"}); err == nil {
		t.Fatal("an unknown config command")
	}
}

func TestLintMigrateLintUpgradeAndDocsDiff(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n\ngo 1.27\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n\nimport (\n\t\"context\"\n\t\"database/sql\"\n)\n\nfunc F(ctx context.Context, db *sql.DB, name string) {\n\t_, _ = db.ExecContext(context.Background(), \"DELETE FROM t WHERE n = '\"+name+\"'\")\n}\n"), 0o600)
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	_ = os.Chdir(dir)
	out, err := stdio(t, "", func() error { return cmdLint(nil) })
	if err == nil || !strings.Contains(out, "sql-concat") || !strings.Contains(out, "background-context") {
		t.Fatalf("lint finds both: %v\n%s", err, out)
	}
	if _, err := stdio(t, "", func() error { return cmdLint([]string{"--fail-on", "none"}) }); err != nil {
		t.Fatalf("--fail-on none: %v", err)
	}
	mig := filepath.Join(dir, "migrations")
	_ = os.MkdirAll(mig, 0o755)
	_ = os.WriteFile(filepath.Join(mig, "001_init.up.sql"), []byte("CREATE TABLE t (id INT);"), 0o600)
	_ = os.WriteFile(filepath.Join(mig, "001_init.down.sql"), []byte("DROP TABLE t;"), 0o600)
	if out, err := stdio(t, "", func() error { return migrateLint([]string{"--dir", mig}) }); err != nil || !strings.Contains(out, "1 migration(s)") {
		t.Fatalf("migrate lint: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return cmdUpgrade([]string{dir, "--fail-on", "none"}) }); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error { return printTemplatesForTest() }); err != nil || !strings.Contains(out, "rest") || !strings.Contains(out, "worker") {
		t.Fatalf("new --list: %v\n%s", err, out)
	}
	oldD := `{"schema":"graft.api/v1","endpoints":[{"method":"GET","path":"/a","name":"a"},{"method":"GET","path":"/b","name":"b"}]}`
	newD := `{"schema":"graft.api/v1","endpoints":[{"method":"GET","path":"/a","name":"a"}]}`
	_ = os.WriteFile(filepath.Join(dir, "old.json"), []byte(oldD), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "new.json"), []byte(newD), 0o600)
	out, err = stdio(t, "", func() error { return cmdDocs([]string{"diff", "old.json", "new.json"}) })
	if err == nil || !strings.Contains(out, "breaking") {
		t.Fatalf("a removed endpoint is breaking: %v\n%s", err, out)
	}
	if out, err := stdio(t, "", func() error {
		return cmdDocs([]string{"diff", "old.json", "new.json", "--fail-on", "none", "--format", "json"})
	}); err != nil || !strings.Contains(out, "{") {
		t.Fatalf("json format: %v\n%s", err, out)
	}
	for _, bad := range [][]string{nil, {"diff", "old.json"}, {"diff", "old.json", "new.json", "--fail-on", "x"}, {"nope"}} {
		if _, err := stdio(t, "", func() error { return cmdDocs(bad) }); err == nil {
			t.Errorf("docs %v accepted", bad)
		}
	}
}

func printTemplatesForTest() error { return cmdNew([]string{"--list"}) }
