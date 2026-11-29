package e2e

import (
	"strings"
	"testing"
	"time"
)

const backendsAPI = "/api/v1/samples/backends"

func TestE2EPluggableBackends(t *testing.T) {
	app := startHarness(t)

	var view BackendsView
	app.GET(backendsAPI).ExpectStatus(200).ExpectContract().JSON(&view)
	if view.CacheDriver != "memory" || strings.Join(view.Datasources, ",") != "default,reporting" ||
		strings.Join(view.Brokers, ",") != "default,audit" {
		t.Fatalf("the sample should run with memory cache, two databases and two brokers: %+v", view)
	}

	var c AuditCount
	app.GET(backendsAPI + "/audit/count").ExpectStatus(200).ExpectContract().JSON(&c)
	if c.Count != 0 {
		t.Fatalf("%+v", c)
	}
	app.POST(backendsAPI + "/audit").JSON(map[string]any{"actor": "ada", "action": "login"}).ExpectStatus(202)
	// The event travels through the audit broker into the reporting database, and the
	// write invalidates the count cached above (its TTL is 5s, so a stale hit would time out).
	deadline := time.Now().Add(4 * time.Second)
	for {
		app.GET(backendsAPI + "/audit/count").ExpectStatus(200).JSON(&c)
		if c.Count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the audit event never reached the reporting database (or the cache was not invalidated): %+v", c)
		}
		time.Sleep(50 * time.Millisecond)
	}
	app.POST(backendsAPI + "/audit").JSON(map[string]any{"actor": ""}).ExpectStatus(422)
}
