package main

import "fmt"

// The contracts other than HTTP: gRPC methods, topics, jobs and events.
// Their message types are compared with the endpoint types (see
// classifyTypes); here, what is added, removed or changed about each.

func indexBy(v any, key func(map[string]any) string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, x := range list(v) {
		m := obj(x)
		out[key(m)] = m
	}
	return out
}

func (d *differ) rpc(oldD, newD map[string]any) {
	key := func(m map[string]any) string { return "rpc " + str(m["service"]) + "/" + str(m["method"]) }
	o, n := indexBy(oldD["rpc"], key), indexBy(newD["rpc"], key)
	for _, k := range sortedKeys(o) {
		om := o[k]
		nm, ok := n[k]
		if !ok {
			d.add("breaking", k, "method removed")
			continue
		}
		if os, ns := str(om["stream"]), str(nm["stream"]); os != ns {
			d.add("breaking", k, fmt.Sprintf("streaming changed from %s to %s", os, ns))
		}
		for _, side := range []string{"request", "response"} {
			if ot, nt := str(om[side]), str(nm[side]); ot != nt {
				d.add("breaking", k, fmt.Sprintf("%s message changed from %s to %s", side, ot, nt))
			}
		}
		d.auth(k, om, nm)
		if ot, nt := str(om["timeout"]), str(nm["timeout"]); ot != nt {
			d.add("warning", k, fmt.Sprintf("timeout changed from %q to %q", ot, nt))
		}
		oe, ne := strSet(om["errors"]), strSet(nm["errors"])
		for _, c := range sortedKeys(ne) {
			if !oe[c] {
				d.add("info", k, "can now return error "+c+" (clients may need to handle it)")
			}
		}
	}
	for _, k := range sortedKeys(n) {
		if _, ok := o[k]; !ok {
			d.add("info", k, "method added")
		}
	}
}

func (d *differ) topics(oldD, newD map[string]any) {
	key := func(m map[string]any) string { return "topic " + str(m["name"]) }
	o, n := indexBy(oldD["topics"], key), indexBy(newD["topics"], key)
	for _, k := range sortedKeys(o) {
		ot := o[k]
		nt, ok := n[k]
		if !ok {
			d.add("breaking", k, "topic removed: its consumers in other services receive nothing more")
			continue
		}
		ov, nv := fmt.Sprint(ot["version"]), fmt.Sprint(nt["version"])
		if om, nm := str(ot["message"]), str(nt["message"]); om != nm {
			if ov != nv {
				d.add("warning", k, fmt.Sprintf("message changed from %s to %s with schema version %s -> %s: consumers must handle both while the release rolls out", om, nm, ov, nv))
			} else {
				d.add("breaking", k, fmt.Sprintf("message changed from %s to %s without a new schema version (messaging.WithVersion)", om, nm))
			}
		} else if ov != nv {
			d.add("warning", k, fmt.Sprintf("schema version %s -> %s: consumers must handle both while the release rolls out", ov, nv))
		}
		if oc, nc := str(ot["content_type"]), str(nt["content_type"]); oc != nc {
			d.add("breaking", k, fmt.Sprintf("content type changed from %s to %s: consumers cannot decode the new messages", oc, nc))
		}
		og, ng := consumerGroups(ot), consumerGroups(nt)
		for _, g := range sortedKeys(og) {
			if _, ok := ng[g]; !ok {
				d.add("warning", k, "consumer group "+g+" removed: messages published to it are no longer processed here")
			}
		}
		for _, g := range sortedKeys(ng) {
			if _, ok := og[g]; !ok {
				d.add("info", k, "consumer group "+g+" added")
			} else if boolean(og[g]["dead_letter"]) && !boolean(ng[g]["dead_letter"]) {
				d.add("warning", k, "consumer group "+g+" no longer dead-letters failed messages: they are dropped")
			}
		}
	}
	for _, k := range sortedKeys(n) {
		if _, ok := o[k]; !ok {
			d.add("info", k, "topic added")
		}
	}
}

func consumerGroups(t map[string]any) map[string]map[string]any {
	return indexBy(t["consumers"], func(m map[string]any) string { return str(m["group"]) })
}

func (d *differ) jobs(oldD, newD map[string]any) {
	key := func(m map[string]any) string { return "job " + str(m["name"]) }
	o, n := indexBy(oldD["jobs"], key), indexBy(newD["jobs"], key)
	for _, k := range sortedKeys(o) {
		oj := o[k]
		nj, ok := n[k]
		if !ok {
			if boolean(oj["handled"]) {
				d.add("breaking", k, "job removed: jobs already queued under this name will never run")
			} else {
				d.add("info", k, "job removed")
			}
			continue
		}
		if op, np := str(oj["payload"]), str(nj["payload"]); op != np {
			d.add("breaking", k, fmt.Sprintf("payload changed from %s to %s: jobs already queued carry the old payload", op, np))
		}
		if boolean(oj["handled"]) && !boolean(nj["handled"]) {
			d.add("warning", k, "no longer handled by this service: queued jobs wait for another one")
		}
		if oq, nq := str(oj["queue"]), str(nj["queue"]); oq != nq {
			d.add("warning", k, fmt.Sprintf("queue changed from %s to %s: workers of the old queue stop taking it", oq, nq))
		}
		os, ns := schedules(oj), schedules(nj)
		for _, s := range sortedKeys(os) {
			nsch, ok := ns[s]
			switch {
			case !ok:
				d.add("warning", k, "schedule "+s+" removed")
			case str(os[s]["schedule"]) != str(nsch["schedule"]):
				d.add("info", k, fmt.Sprintf("schedule %s changed from %q to %q", s, str(os[s]["schedule"]), str(nsch["schedule"])))
			}
		}
		for _, s := range sortedKeys(ns) {
			if _, ok := os[s]; !ok {
				d.add("info", k, "schedule "+s+" added")
			}
		}
	}
	for _, k := range sortedKeys(n) {
		if _, ok := o[k]; !ok {
			d.add("info", k, "job added")
		}
	}
}

func schedules(j map[string]any) map[string]map[string]any {
	return indexBy(j["schedules"], func(m map[string]any) string { return str(m["name"]) })
}

// events are in-process: a change is checked by the compiler, so only
// reported.
func (d *differ) events(oldD, newD map[string]any) {
	key := func(m map[string]any) string { return "event " + str(m["type"]) }
	o, n := indexBy(oldD["events"], key), indexBy(newD["events"], key)
	for _, k := range sortedKeys(o) {
		if _, ok := n[k]; !ok {
			d.add("info", k, "no longer subscribed to")
		}
	}
	for _, k := range sortedKeys(n) {
		if _, ok := o[k]; !ok {
			d.add("info", k, "subscribed to")
		}
	}
}
