package e2e

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/Octophyn/graft/web"
)

// The descriptor lists every contract of the service, not only HTTP: the
// gRPC methods (messages from their protobuf descriptors), the topics with
// their consumer groups, the jobs with their schedules, and the AsyncAPI
// document of the topics.
func TestDescriptorCoversEveryProtocol(t *testing.T) {
	app := startHarness(t)
	d := app.Descriptor()

	rpcs := map[string]web.RPCDoc{}
	for _, m := range d.RPC {
		rpcs[m.Service+"/"+m.Method] = m
	}
	greet := rpcs["e2e.v1.Greeter/Greet"]
	if greet.Stream != "unary" || greet.Request != "string" || !greet.Public || len(greet.Errors) != 1 || greet.Errors[0] != "NAME_REQUIRED" {
		t.Errorf("Greet: %+v", greet)
	}
	if c := rpcs["e2e.v1.Greeter/Countdown"]; c.Stream != "server" {
		t.Errorf("Countdown: %+v", c)
	}
	if a := rpcs["e2e.v1.Greeter/Audit"]; a.Auth == nil || len(a.Auth.Scopes) != 1 || a.Request != "google.protobuf.Empty" {
		t.Errorf("Audit: %+v", a)
	}
	if w := rpcs["e2e.v1.Greeter/WhoseTenant"]; w.Tenant != "required" {
		t.Errorf("WhoseTenant: %+v", w)
	}
	found := false
	for _, e := range d.Errors {
		if e.Code == "NAME_REQUIRED" {
			found = slices.Contains(e.Endpoints, "rpc:e2e.v1.Greeter/Greet")
		}
	}
	if !found {
		t.Error("the error catalogue names the gRPC method that returns NAME_REQUIRED")
	}

	topics := map[string]web.TopicDoc{}
	for _, tp := range d.Topics {
		topics[tp.Name] = tp
	}
	nc := topics["notes.created"]
	if nc.Message != "NoteCreatedEvent" || nc.ContentType != "application/json" || nc.DeadLetter != "notes.created.dlq" ||
		len(nc.Consumers) != 1 || nc.Consumers[0].Group != "note-index" || !nc.Consumers[0].DeadLetter {
		t.Errorf("notes.created: %+v", nc)
	}
	if a := topics["audit.events"]; a.Message != "AuditEvent" || len(a.Consumers) != 0 {
		t.Errorf("a published-only topic is listed: %+v", a)
	}
	if d.Types["NoteCreatedEvent"] == nil {
		t.Error("the message type is in the shared type catalogue")
	}

	jobs := map[string]web.JobDoc{}
	for _, j := range d.Jobs {
		jobs[j.Name] = j
	}
	if j := jobs["notes.created"]; j.Payload != "NoteCreated" || !j.Handled || j.MaxAttempts != 4 || j.Queue != "default" {
		t.Errorf("notes.created job: %+v", j)
	}
	if j := jobs["notes.digest"]; len(j.Schedules) != 1 || j.Schedules[0].Schedule != "@hourly" {
		t.Errorf("notes.digest schedule: %+v", j)
	}

	// The artifacts: the AsyncAPI document of the topics next to the descriptor.
	arts, err := app.Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	var async map[string]any
	if err := json.Unmarshal(arts["asyncapi.json"], &async); err != nil {
		t.Fatalf("asyncapi.json: %v", err)
	}
	if async["asyncapi"] != "3.0.0" {
		t.Fatalf("asyncapi: %v", async["asyncapi"])
	}
	ch, _ := async["channels"].(map[string]any)
	if _, ok := ch["notes.created"]; !ok {
		t.Fatalf("channels: %v", ch)
	}
	ops, _ := async["operations"].(map[string]any)
	if _, ok := ops["notes.created_note-index_receive"]; !ok {
		t.Errorf("a receive operation per consumer group: %v", ops)
	}
	if _, ok := ops["audit.events_send"]; !ok {
		t.Errorf("a send operation for a published-only topic: %v", ops)
	}
	schemas, _ := async["components"].(map[string]any)["schemas"].(map[string]any)
	if _, ok := schemas["NoteCreatedEvent"]; !ok {
		t.Errorf("the payload schema: %v", schemas)
	}
}
