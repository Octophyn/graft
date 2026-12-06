package main

import (
	"strings"
	"testing"
)

const surfaceBase = `{
 "schema":"graft.api/v1","endpoints":[],
 "rpc":[{"service":"users.v1.Users","method":"Get","stream":"unary","request":"users.v1.GetReq","response":"users.v1.User"},
        {"service":"users.v1.Users","method":"Watch","stream":"server","request":"users.v1.GetReq","response":"users.v1.User"}],
 "topics":[{"name":"orders.placed","message":"OrderPlaced","content_type":"application/json","version":1,
            "consumers":[{"group":"billing","dead_letter":true}]},
           {"name":"orders.old","message":"OrderPlaced","content_type":"application/json","version":1}],
 "jobs":[{"name":"receipt","payload":"Receipt","queue":"default","handled":true,
          "schedules":[{"name":"nightly","schedule":"0 2 * * *"}]}],
 "events":[{"type":"UserCreated"}],
 "types":{
  "users.v1.GetReq":{"name":"users.v1.GetReq","fields":[{"name":"id","type":"int64"}]},
  "users.v1.User":{"name":"users.v1.User","fields":[{"name":"id","type":"int64"},{"name":"email","type":"string"}]},
  "OrderPlaced":{"name":"OrderPlaced","fields":[{"name":"id","type":"int64","required":true},{"name":"total","type":"int64"}]},
  "Receipt":{"name":"Receipt","fields":[{"name":"order_id","type":"int64"}]}
 },
 "errors":[]
}`

func TestDiffSurfaces(t *testing.T) {
	if cs := diffDescriptors(descriptor(t, surfaceBase), descriptor(t, surfaceBase)); len(cs) != 0 {
		t.Fatalf("identical: %+v", cs)
	}
	cases := map[string]struct {
		edit  func(string) string
		level string
		want  string
	}{
		"rpc removed": {func(s string) string {
			return strings.Replace(s, `,
        {"service":"users.v1.Users","method":"Watch","stream":"server","request":"users.v1.GetReq","response":"users.v1.User"}`, "", 1)
		}, "breaking", "rpc users.v1.Users/Watch method removed"},
		"rpc streaming": {func(s string) string { return strings.Replace(s, `"stream":"server"`, `"stream":"bidi"`, 1) }, "breaking", "streaming changed from server to bidi"},
		"rpc auth":      {func(s string) string { return strings.Replace(s, `"method":"Get",`, `"method":"Get","auth":{},`, 1) }, "breaking", "authentication now required"},
		"rpc response field removed": {func(s string) string {
			return strings.Replace(s, `{"name":"id","type":"int64"},{"name":"email","type":"string"}`, `{"name":"id","type":"int64"}`, 1)
		}, "breaking", "type users.v1.User response field removed: field email"},
		"topic removed": {func(s string) string {
			return strings.Replace(s, `,
           {"name":"orders.old","message":"OrderPlaced","content_type":"application/json","version":1}`, "", 1)
		}, "breaking", "topic orders.old topic removed"},
		"topic message without version": {func(s string) string {
			return strings.Replace(s, `"name":"orders.placed","message":"OrderPlaced"`, `"name":"orders.placed","message":"Receipt"`, 1)
		}, "breaking", "without a new schema version"},
		"topic message with version": {func(s string) string {
			return strings.Replace(s, `"name":"orders.placed","message":"OrderPlaced","content_type":"application/json","version":1`,
				`"name":"orders.placed","message":"Receipt","content_type":"application/json","version":2`, 1)
		}, "warning", "schema version 1 -> 2"},
		"topic codec": {func(s string) string {
			return strings.Replace(s, `"application/json","version":1,`, `"application/x-protobuf","version":1,`, 1)
		}, "breaking", "content type changed"},
		"message field removed": {func(s string) string { return strings.Replace(s, `,{"name":"total","type":"int64"}`, "", 1) }, "breaking", "type OrderPlaced response field removed: field total"},
		"message gains a required field": {func(s string) string {
			return strings.Replace(s, `{"name":"total","type":"int64"}`, `{"name":"total","type":"int64"},{"name":"currency","type":"string","required":true}`, 1)
		}, "breaking", "new required request field: field currency"},
		"consumer group removed": {func(s string) string {
			return strings.Replace(s, `{"group":"billing","dead_letter":true}`, ``, 1)
		}, "warning", "consumer group billing removed"},
		"dead letters off": {func(s string) string {
			return strings.Replace(s, `{"group":"billing","dead_letter":true}`, `{"group":"billing"}`, 1)
		}, "warning", "no longer dead-letters"},
		"job removed": {func(s string) string {
			return strings.Replace(s, `"name":"receipt"`, `"name":"receipt2"`, 1)
		}, "breaking", "job receipt job removed: jobs already queued"},
		"job payload": {func(s string) string { return strings.Replace(s, `"payload":"Receipt"`, `"payload":"OrderPlaced"`, 1) }, "breaking", "jobs already queued carry the old payload"},
		"job payload field retyped": {func(s string) string {
			return strings.Replace(s, `{"name":"order_id","type":"int64"}`, `{"name":"order_id","type":"string"}`, 1)
		}, "breaking", "type Receipt field order_id type changed from int64 to string"},
		"job no longer handled": {func(s string) string { return strings.Replace(s, `"handled":true,`, ``, 1) }, "warning", "no longer handled"},
		"schedule removed":      {func(s string) string { return strings.Replace(s, `{"name":"nightly","schedule":"0 2 * * *"}`, ``, 1) }, "warning", "schedule nightly removed"},
		"schedule changed":      {func(s string) string { return strings.Replace(s, `"0 2 * * *"`, `"0 3 * * *"`, 1) }, "info", `schedule nightly changed from "0 2 * * *" to "0 3 * * *"`},
		"event gone":            {func(s string) string { return strings.Replace(s, `{"type":"UserCreated"}`, ``, 1) }, "info", "event UserCreated no longer subscribed to"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cs := diffDescriptors(descriptor(t, surfaceBase), descriptor(t, c.edit(surfaceBase)))
			if !find(cs, c.level, c.want) {
				t.Fatalf("want %s %q, got %+v", c.level, c.want, cs)
			}
		})
	}
}
