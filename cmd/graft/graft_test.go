package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// descriptor builds a descriptor via JSON so tests read like real files.
func descriptor(t *testing.T, s string) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

const base = `{
 "schema":"graft.api/v1",
 "endpoints":[
  {"name":"users.get","method":"GET","path":"/users/{id}",
   "params":[{"name":"id","in":"path","type":"int","required":true},
             {"name":"expand","in":"query","type":"string","enum":["a","b"],"rules":["maxlen=5"]}],
   "responses":[{"status":200,"type":"User","kind":"success"},{"status":404,"kind":"extra"}],
   "errors":["USER_NOT_FOUND","INTERNAL"]},
  {"name":"users.create","method":"POST","path":"/users",
   "body":{"content_type":"application/json","type":"CreateUser","fields":[{"name":"email","type":"string","required":true}]},
   "responses":[{"status":201,"type":"User","kind":"success"}]},
  {"name":"users.old","method":"GET","path":"/old","responses":[{"status":200,"kind":"success"}]}
 ],
 "types":{
  "User":{"name":"User","fields":[{"name":"id","type":"int"},{"name":"email","type":"string"},{"name":"nick","type":"string"}]},
  "CreateUser":{"name":"CreateUser","fields":[{"name":"email","type":"string","required":true}]}
 },
 "errors":[{"code":"USER_NOT_FOUND","status":404}]
}`

func find(cs []Change, level, substr string) bool {
	for _, c := range cs {
		if c.Level == level && strings.Contains(c.Where+" "+c.What, substr) {
			return true
		}
	}
	return false
}

func TestDiffIdenticalIsEmpty(t *testing.T) {
	if cs := diffDescriptors(descriptor(t, base), descriptor(t, base)); len(cs) != 0 {
		t.Fatalf("%+v", cs)
	}
}

func TestDiffBreakingChanges(t *testing.T) {
	cases := map[string]struct {
		edit  func(string) string
		level string
		want  string
	}{
		"endpoint removed": {func(s string) string {
			return strings.Replace(s, `,
  {"name":"users.old","method":"GET","path":"/old","responses":[{"status":200,"kind":"success"}]}`, "", 1)
		}, "breaking", "endpoint removed"},
		"route changed": {func(s string) string { return strings.Replace(s, `"/users/{id}"`, `"/people/{id}"`, 1) }, "breaking", "route changed"},
		"param retyped": {func(s string) string {
			return strings.Replace(s, `{"name":"id","in":"path","type":"int"`, `{"name":"id","in":"path","type":"string"`, 1)
		}, "breaking", "type changed from int to string"},
		"new required body field": {func(s string) string {
			return strings.Replace(s, `"fields":[{"name":"email","type":"string","required":true}]},
   "responses"`, `"fields":[{"name":"email","type":"string","required":true},{"name":"age","type":"int","required":true}]},
   "responses"`, 1)
		}, "breaking", "new required request field: body.age"},
		"param became required": {func(s string) string {
			return strings.Replace(s, `{"name":"expand","in":"query","type":"string"`, `{"name":"expand","in":"query","type":"string","required":true`, 1)
		}, "breaking", "query expand is now required"},
		"enum narrowed": {func(s string) string { return strings.Replace(s, `"enum":["a","b"]`, `"enum":["a"]`, 1) }, "breaking", `no longer accepts "b"`},
		"response removed": {func(s string) string {
			return strings.Replace(s, `,{"status":404,"kind":"extra"}`, "", 1)
		}, "breaking", "response 404 removed"},
		"response body retyped": {func(s string) string {
			return strings.Replace(s, `"status":200,"type":"User"`, `"status":200,"type":"Account"`, 1)
		}, "breaking", "response 200 body type changed"},
		"response field removed": {func(s string) string {
			return strings.Replace(s, `,{"name":"nick","type":"string"}`, "", 1)
		}, "breaking", "response field removed: field nick"},
		"auth added": {func(s string) string {
			return strings.Replace(s, `"name":"users.old","method":"GET"`, `"name":"users.old","auth":{"scopes":["x"]},"method":"GET"`, 1)
		}, "breaking", "authentication now required"},
		"error status changed": {func(s string) string {
			return strings.Replace(s, `"code":"USER_NOT_FOUND","status":404`, `"code":"USER_NOT_FOUND","status":410`, 1)
		}, "breaking", "status changed from 404 to 410"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cs := diffDescriptors(descriptor(t, base), descriptor(t, c.edit(base)))
			if !find(cs, c.level, c.want) {
				t.Fatalf("want %s %q, got %+v", c.level, c.want, cs)
			}
		})
	}
}

func TestDiffNonBreakingChanges(t *testing.T) {
	cases := map[string]struct {
		edit func(string) string
		want string
	}{
		"endpoint added": {func(s string) string {
			return strings.Replace(s, `"endpoints":[`, `"endpoints":[{"name":"users.list","method":"GET","path":"/users","responses":[{"status":200,"kind":"success"}]},`, 1)
		}, "endpoint added"},
		"optional param added": {func(s string) string {
			return strings.Replace(s, `{"name":"expand"`, `{"name":"fields","in":"query","type":"string"},{"name":"expand"`, 1)
		}, "request field added: query fields"},
		"response field added": {func(s string) string {
			return strings.Replace(s, `{"name":"nick","type":"string"}`, `{"name":"nick","type":"string"},{"name":"bio","type":"string"}`, 1)
		}, "response field added: field bio"},
		"error added": {func(s string) string {
			return strings.Replace(s, `"errors":["USER_NOT_FOUND","INTERNAL"]`, `"errors":["USER_NOT_FOUND","INTERNAL","RATE_LIMITED"]`, 1)
		}, "can now return error RATE_LIMITED"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cs := diffDescriptors(descriptor(t, base), descriptor(t, c.edit(base)))
			for _, ch := range cs {
				if ch.Level == "breaking" {
					t.Fatalf("must not be breaking: %+v", ch)
				}
			}
			if c.want != "" && !find(cs, "info", c.want) {
				t.Fatalf("want info %q, got %+v", c.want, cs)
			}
		})
	}
}

func TestDiffRulesAreWarningsAndSortedBySeverity(t *testing.T) {
	cs := diffDescriptors(descriptor(t, base), descriptor(t, strings.NewReplacer(
		`"rules":["maxlen=5"]`, `"rules":["maxlen=3"]`,
		`"path":"/users"`, `"path":"/members"`).Replace(base)))
	if !find(cs, "warning", "rules changed") || !find(cs, "breaking", "route changed") {
		t.Fatalf("%+v", cs)
	}
	if cs[0].Level != "breaking" {
		t.Fatalf("breaking changes first: %+v", cs)
	}
}

func TestFailThreshold(t *testing.T) {
	c := map[string]int{"warning": 1}
	if failed(c, "breaking") || !failed(c, "warning") || failed(c, "none") {
		t.Fatal("thresholds wrong")
	}
	if !failed(map[string]int{"breaking": 1}, "breaking") {
		t.Fatal("breaking must fail")
	}
}

func TestLoadDescriptorRejectsOtherJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.json")
	_ = os.WriteFile(p, []byte(`{"openapi":"3.1.0"}`), 0o644)
	if _, err := loadDescriptor(p); err == nil || !strings.Contains(err.Error(), "not a Graft API descriptor") {
		t.Fatalf("%v", err)
	}
}

func TestParseArgs(t *testing.T) {
	pos, f, err := parseArgs([]string{"a", "--out", "x", "b", "--fail-on=warning"}, "out", "fail-on")
	if err != nil || strings.Join(pos, ",") != "a,b" || f["out"] != "x" || f["fail-on"] != "warning" {
		t.Fatalf("%v %v %v", pos, f, err)
	}
	if _, _, err := parseArgs([]string{"--nope"}, "out"); err == nil {
		t.Fatal("unknown flag must fail")
	}
	if _, _, err := parseArgs([]string{"--out"}, "out"); err == nil {
		t.Fatal("missing value must fail")
	}
}

func TestDoctorChecks(t *testing.T) {
	desc := descriptor(t, `{"schema":"graft.api/v1","endpoints":[
	 {"name":"a","method":"POST","path":"/a","summary":"x"},
	 {"name":"a","method":"GET","path":"/b","summary":"x","body":{"type":"T"}},
	 {"method":"GET","path":"/c","summary":"x","deprecated":{"sunset":"2020-01-01"}},
	 {"name":"d","method":"DELETE","path":"/d","summary":"x","auth":{}},
	 {"name":"login","method":"POST","path":"/login","summary":"x","public":true},
	 {"name":"soon","method":"GET","path":"/soon","summary":"x","deprecated":{"sunset":"2026-01-15T00:00:00Z","replacement":"/new"}}]}`)
	rep := graft.Report{App: graft.Info{Profile: "prod"}, Config: []config.Entry{{Key: "server.docs", Value: "on", Source: "env"}, {Key: "x.y", Source: "unset"}}}
	fs := checks(rep, desc, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	has := func(level, where, sub string) bool {
		for _, f := range fs {
			if f.level == level && strings.Contains(f.where, where) && strings.Contains(f.msg, sub) {
				return true
			}
		}
		return false
	}
	for _, w := range []struct{ level, where, sub string }{
		{"error", "a", "duplicate endpoint name"},
		{"error", "GET /c", "past its sunset"},
		{"info", "GET /c", "no Replacement"},
		{"warning", "soon", "within 30 days"},
		{"warning", "a", "mutating endpoint declares no Auth"},
		{"warning", "GET /c", "no Name"},
		{"warning", "a", "GET endpoint declares a request body"},
		{"warning", "server.docs", "prod profile"},
	} {
		if !has(w.level, w.where, w.sub) {
			t.Errorf("missing %+v in %+v", w, fs)
		}
	}
	if has("warning", "d", "no Auth") {
		t.Error("endpoint d declares auth")
	}
	if has("warning", "login", "no Auth") {
		t.Error("a Public endpoint is deliberately open, not a finding")
	}
	if fs[0].level != "error" {
		t.Error("errors sort first")
	}
}

func TestNewScaffoldsAProject(t *testing.T) {
	dir := t.TempDir()
	d := projectData{Name: "svc", Module: "example.com/svc", GoVersion: "1.27.3", GoMinor: "1.27",
		GraftVersion: "v0.0.0", Replace: "/src/graft", EnvPrefix: "SVC", Template: "rest", ReplaceModules: publishedModules}
	projectTemplates[0].set(&d) // rest
	if err := render(dir, d); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"go.mod", "main.go", "app_test.go", ".gitignore", "Dockerfile", "README.md",
		"config/config.yaml", "config/config-dev.yaml", "config/config-prod.yaml", "internal/hello/hello.go",
		"internal/notes/notes.go", "migrations/migrations.go", "migrations/001_init.up.sql"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	for _, f := range []string{"internal/greeter", "internal/worker"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("%s belongs to another template", f)
		}
	}
	mod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	if !strings.Contains(string(mod), "module example.com/svc") || !strings.Contains(string(mod), "=> /src/graft/web") {
		t.Fatalf("%s", mod)
	}
	main, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	if !strings.Contains(string(main), `"example.com/svc/internal/hello"`) || !strings.Contains(string(main), `graft.Name("svc")`) {
		t.Fatalf("%s", main)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, "config/config.yaml"))
	if !strings.Contains(string(cfg), "SVC_<SECTION>_<KEY>") {
		t.Fatalf("%s", cfg)
	}
}

func TestProjectNameValidation(t *testing.T) {
	for _, bad := range []string{"Bad", "1x", "a_b", "a b", "../x"} {
		if projectName.MatchString(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
	for _, ok := range []string{"orders", "order-service", "a1"} {
		if !projectName.MatchString(ok) {
			t.Errorf("%q should be accepted", ok)
		}
	}
}

func TestDoctorBackendChecks(t *testing.T) {
	rep := graft.Report{App: graft.Info{Profile: "prod"}, Config: []config.Entry{
		{Key: "cache.driver", Value: "memory", Source: "default"},
		{Key: "cache.on_error", Value: "fail_closed", Source: "env"},
		{Key: "messaging.driver", Value: "memory", Source: "default"},
		{Key: "database.driver", Value: "sqlite", Source: "config.yaml"},
		{Key: "database.datasources.reporting.driver", Value: "sqlite3", Source: "config.yaml"},
		{Key: "database.dsn", Value: "******", Source: "config.yaml"},
		{Key: "cache.redis.password", Value: "******", Source: "env"},
	}}
	fs := checks(rep, nil, time.Now())
	has := func(level, where, sub string) bool {
		for _, f := range fs {
			if f.level == level && strings.Contains(f.where, where) && strings.Contains(f.msg, sub) {
				return true
			}
		}
		return false
	}
	for _, w := range []struct{ level, where, sub string }{
		{"info", "cache.driver", "per replica"},
		{"info", "cache.on_error", "fail_closed"},
		{"warning", "messaging.driver", "in-memory broker"},
		{"warning", "database.driver", "SQLite"},
		{"warning", "datasources.reporting.driver", "SQLite"},
		{"warning", "database.dsn", "secret is set in config.yaml"},
	} {
		if w.sub == "per replica" {
			w.sub = "own copy"
		}
		if !has(w.level, w.where, w.sub) {
			t.Errorf("missing %+v in %+v", w, fs)
		}
	}
	if has("warning", "cache.redis.password", "secret") {
		t.Error("a secret from the environment is fine")
	}
	rep.App.Profile = "dev"
	if fs = checks(rep, nil, time.Now()); len(fs) != 1 { // only the fail_closed note applies outside prod
		t.Errorf("dev profile should only note fail_closed: %+v", fs)
	}
}
