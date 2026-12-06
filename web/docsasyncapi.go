package web

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// BuildAsyncAPI returns an AsyncAPI 3.0 document for the descriptor's topics
// (nil when there are none), for schema registries, event catalogues and
// AsyncAPI tooling: one channel per topic with its message, the Graft
// envelope headers and payload schema, a receive operation per consumer group
// of this service, and a send operation for a topic it declares without
// consuming (a topic declared to be published). A topic this service both
// publishes and consumes shows only its receive operations: publishing is not
// declared, so it cannot be told apart from consuming.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
func BuildAsyncAPI(d *Descriptor) map[string]any {
	if len(d.Topics) == 0 {
		return nil
	}
	info := map[string]any{"title": orDefault(d.App.Title, orDefault(d.App.Name, "API")), "version": orDefault(d.App.Version, "0.0.0")}
	if d.App.Description != "" {
		info["description"] = d.App.Description
	}
	channels := map[string]any{}
	operations := map[string]any{}
	messages := map[string]any{}
	schemas := map[string]any{}
	for _, t := range d.Topics {
		id := asyncID(t.Name)
		msgID := asyncID(t.Message)
		if msgID == "" {
			msgID = id + "_message"
		}
		ct := orDefault(t.ContentType, "application/json")
		msg := map[string]any{"name": t.Message, "contentType": ct, "payload": typeSchema(t.Message, d),
			"headers": envelopeHeaders()}
		if td := d.Types[t.Message]; td != nil && td.Doc != "" {
			msg["summary"] = td.Doc
		}
		if ct != "application/json" {
			// A non-JSON codec (protobuf, Avro): the schema describes the
			// fields, the bytes are the codec's.
			msg["payload"] = map[string]any{"schemaFormat": "application/schema+json;version=draft-07", "schema": typeSchema(t.Message, d)}
		}
		messages[msgID] = msg
		reachable(t.Message, d, schemas)
		ch := map[string]any{"address": t.Name, "messages": map[string]any{msgID: map[string]any{"$ref": "#/components/messages/" + msgID}}}
		desc := []string{}
		if t.Version > 0 {
			desc = append(desc, "schema version "+strconv.Itoa(t.Version)+" (the graft-schema-version header)")
		}
		if t.DeadLetter != "" {
			desc = append(desc, "failed messages go to "+t.DeadLetter)
		}
		if len(desc) > 0 {
			ch["description"] = strings.Join(desc, "; ")
		}
		channels[id] = ch
		ref := func() map[string]any { return map[string]any{"$ref": "#/channels/" + id} }
		msgRef := []any{map[string]any{"$ref": "#/channels/" + id + "/messages/" + msgID}}
		if len(t.Consumers) == 0 {
			operations[id+"_send"] = map[string]any{"action": "send", "channel": ref(), "messages": msgRef}
		}
		for _, c := range t.Consumers {
			op := map[string]any{"action": "receive", "channel": ref(), "messages": msgRef,
				"summary": "consumer group " + c.Group, "x-graft-group": c.Group}
			if c.MaxAttempts > 0 {
				op["x-graft-max-attempts"] = c.MaxAttempts
			}
			operations[id+"_"+asyncID(c.Group)+"_receive"] = op
		}
	}
	return map[string]any{
		"asyncapi":           "3.0.0",
		"info":               info,
		"defaultContentType": "application/json",
		"channels":           channels,
		"operations":         operations,
		"components":         map[string]any{"messages": messages, "schemas": schemas},
	}
}

// envelopeHeaders are the headers Graft puts on every message.
func envelopeHeaders() map[string]any {
	h := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	return map[string]any{"type": "object", "properties": map[string]any{
		"graft-message-id":     h("unique and stable across redelivery: deduplicate on it"),
		"graft-request-id":     h("the request id of the publisher"),
		"graft-tenant":         h("the tenant of the publisher"),
		"graft-published-at":   h("RFC 3339, UTC"),
		"graft-content-type":   h("the codec"),
		"graft-schema-version": h("the topic's schema version"),
		"graft-payload-type":   h("the Go type of the payload"),
		"traceparent":          h("W3C trace context"),
	}, "required": []string{"graft-message-id", "graft-published-at", "graft-content-type", "graft-schema-version"}}
}

var asyncUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func asyncID(s string) string { return asyncUnsafe.ReplaceAllString(s, "_") }

// reachable adds the schemas of t and every type it refers to.
func reachable(t string, d *Descriptor, into map[string]any) {
	for _, tok := range typeTokens(t) {
		td, ok := d.Types[tok]
		if !ok {
			continue
		}
		name := schemaName(tok)
		if _, done := into[name]; done {
			continue
		}
		into[name] = objectSchema(td.Doc, td.Fields, d)
		fields := append([]FieldDoc(nil), td.Fields...)
		sort.Slice(fields, func(i, j int) bool { return fields[i].Name < fields[j].Name })
		for _, f := range fields {
			reachable(f.Type, d, into)
		}
	}
}

var typeTokenRE = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_.<>,]*`)

func typeTokens(t string) []string { return typeTokenRE.FindAllString(t, -1) }
