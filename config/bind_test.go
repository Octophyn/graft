package config

import (
	"strings"
	"testing"
)

// A section given a plain value is an error, not silently ignored; an empty
// section (YAML null) is fine.
func TestSectionGivenAValueIsAnError(t *testing.T) {
	type pool struct{ Size int }
	type db struct {
		Pool pool
	}
	c := FromMap(map[string]any{"db": map[string]any{"pool": 8}})
	if _, err := Bind[db](c, "db"); err == nil || !strings.Contains(err.Error(), "db.pool: is a section") {
		t.Fatalf("db.pool: 8 must be refused: %v", err)
	}
	if _, err := Bind[pool](FromMap(map[string]any{"pool": "big"}), "pool"); err == nil {
		t.Fatal("a bound section given a value must be refused too")
	}
	if _, err := Bind[db](FromMap(map[string]any{"db": map[string]any{"pool": nil}}), "db"); err != nil {
		t.Fatalf("an empty section is fine: %v", err)
	}
	env, err := Load(Options{Dir: t.TempDir(), EnvPrefix: "APP", LookupEnv: func(k string) (string, bool) {
		if k == "APP_DB_POOL" {
			return "8", true
		}
		return "", false
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Bind[db](env, "db"); err == nil || !strings.Contains(err.Error(), "APP_DB_POOL") && !strings.Contains(err.Error(), "env") {
		t.Fatalf("an environment variable naming a section must be refused too: %v", err)
	}
}
