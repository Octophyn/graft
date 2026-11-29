package main

import (
	"fmt"
	"strings"

	"github.com/Octophyn/graft"
)

// backendChecks looks at which cache, database and messaging backends the
// configuration selects. A driver that is configured but not registered, or a
// section that is missing, already fails the build of the application (doctor
// reports that error), so these checks cover what still builds but is wrong
// for production.
func backendChecks(rep graft.Report, add func(level, where, msg string)) {
	prod := rep.App.Profile == "prod" || rep.App.Profile == "production"
	for _, c := range rep.Config {
		switch {
		case c.Key == "cache.driver" && c.Value == "memory" && prod:
			add("info", "config "+c.Key, "caches are in-process in the prod profile: each replica has its own copy, so invalidation does not reach the others. Set cache.driver to a shared backend (redis) if replicas must agree")
		case c.Key == "cache.on_error" && c.Value == "fail_closed":
			add("info", "config "+c.Key, "a cache backend failure returns errors to callers (fail_closed); fail_open degrades to cache misses instead")
		case c.Key == "messaging.driver" && c.Value == "memory" && prod:
			add("warning", "config "+c.Key, "the in-memory broker loses undelivered messages on restart and is not shared between replicas; select a real driver (kafka, nats) in the prod profile")
		case isDatabaseDriverKey(c.Key) && isSQLite(c.Value) && prod:
			add("warning", "config "+c.Key, "SQLite in the prod profile: a single-file database cannot be shared between replicas; use a server database")
		case c.Value == "******" && prod && strings.HasSuffix(c.Source, ".yaml"):
			add("warning", "config "+c.Key, fmt.Sprintf("a secret is set in %s, which is committed with the code; provide it from the environment or a secret store", c.Source))
		}
	}
}

func isDatabaseDriverKey(k string) bool {
	if k == "database.driver" {
		return true
	}
	return strings.HasPrefix(k, "database.datasources.") && strings.HasSuffix(k, ".driver")
}

func isSQLite(v string) bool { return v == "sqlite" || v == "sqlite3" }
