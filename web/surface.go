package web

import (
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/Octophyn/graft"
)

// The contracts other than HTTP (gRPC methods, topics, jobs, events), from
// the components that implement graft.SurfaceDescriber, in the descriptor
// next to the endpoints and sharing its type catalogue.

// RPCDoc is one gRPC method.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type RPCDoc struct {
	Service  string    `json:"service"`
	Method   string    `json:"method"`
	Stream   string    `json:"stream"` // unary | server | client | bidi
	Summary  string    `json:"summary,omitempty"`
	Request  string    `json:"request"`  // a type, see Descriptor.Types
	Response string    `json:"response"` // a type, see Descriptor.Types
	Auth     *AuthSpec `json:"auth,omitempty"`
	Public   bool      `json:"public,omitempty"`
	Tenant   string    `json:"tenant,omitempty"`
	Timeout  string    `json:"timeout,omitempty"`
	Errors   []string  `json:"errors,omitempty"` // codes, see Descriptor.Errors
}

// TopicDoc is a message topic.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type TopicDoc struct {
	Name        string        `json:"name"`
	Message     string        `json:"message"` // a type, see Descriptor.Types
	ContentType string        `json:"content_type,omitempty"`
	Version     int           `json:"version,omitempty"`
	DeadLetter  string        `json:"dead_letter,omitempty"`
	Consumers   []ConsumerDoc `json:"consumers,omitempty"`
}

// ConsumerDoc is a consumer group of a topic in this service.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type ConsumerDoc struct {
	Group       string `json:"group"`
	Concurrency int    `json:"concurrency,omitempty"`
	MaxAttempts int    `json:"max_attempts,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
	DeadLetter  bool   `json:"dead_letter,omitempty"`
}

// JobDoc is a background job.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type JobDoc struct {
	Name        string        `json:"name"`
	Payload     string        `json:"payload"` // a type, see Descriptor.Types
	Queue       string        `json:"queue,omitempty"`
	Priority    int           `json:"priority,omitempty"`
	MaxAttempts int           `json:"max_attempts,omitempty"`
	Handled     bool          `json:"handled,omitempty"`
	Timeout     string        `json:"timeout,omitempty"`
	Schedules   []ScheduleDoc `json:"schedules,omitempty"`
}

// ScheduleDoc is a schedule that enqueues a job.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type ScheduleDoc struct {
	Name     string `json:"name"`
	Schedule string `json:"schedule"`
	CatchUp  string `json:"catch_up,omitempty"`
	Overlap  bool   `json:"overlap,omitempty"`
}

// EventDoc is an in-process event type and its subscribers.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type EventDoc struct {
	Type        string          `json:"type"` // a type, see Descriptor.Types
	Subscribers []SubscriberDoc `json:"subscribers,omitempty"`
}

// SubscriberDoc is a subscriber of an event.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type SubscriberDoc struct {
	Name        string `json:"name"`
	Async       bool   `json:"async,omitempty"`
	AfterCommit bool   `json:"after_commit,omitempty"`
}

// RPCID is how errors and links name a gRPC method: "rpc:Service/Method".
func rpcID(service, method string) string { return "rpc:" + service + "/" + method }

func durationDoc(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return d.String()
}

// surfaces merges the components' surfaces into d.
func (b *descBuilder) surfaces(d *Descriptor, all []graft.Surface) {
	for _, s := range all {
		for _, sh := range s.Shapes {
			b.shape(sh)
		}
	}
	topics := map[string]*TopicDoc{}
	jobs := map[string]*JobDoc{}
	events := map[string]*EventDoc{}
	rpcs := map[string]bool{}
	for _, s := range all {
		for _, m := range s.RPC {
			id := rpcID(m.Service, m.Method)
			if rpcs[id] {
				continue
			}
			rpcs[id] = true
			rd := RPCDoc{Service: m.Service, Method: m.Method, Stream: m.Stream, Summary: m.Summary,
				Request: b.ref(m.Request), Response: b.ref(m.Response), Public: m.Public, Tenant: m.Tenant, Timeout: durationDoc(m.Timeout)}
			if m.Authenticated || len(m.Scopes)+len(m.ScopesAny)+len(m.Roles)+len(m.RolesAny)+len(m.Sources) > 0 {
				rd.Auth = &AuthSpec{Scopes: m.Scopes, ScopesAny: m.ScopesAny, Roles: m.Roles, RolesAny: m.RolesAny, Sources: m.Sources}
			}
			for _, e := range m.Errors {
				if e == nil {
					continue
				}
				b.declare(&errorsFor{code: e.Code, status: e.HTTPStatus, msg: e.Message, retry: e.Retryable}, id)
				rd.Errors = append(rd.Errors, e.Code)
			}
			d.RPC = append(d.RPC, rd)
		}
		for _, t := range s.Topics {
			td := topics[t.Name]
			if td == nil {
				td = &TopicDoc{Name: t.Name}
				topics[t.Name] = td
			}
			if td.Message == "" {
				td.Message = b.ref(t.Message)
			}
			td.ContentType = orDefault(td.ContentType, t.ContentType)
			td.DeadLetter = orDefault(td.DeadLetter, t.DeadLetter)
			if td.Version == 0 {
				td.Version = t.Version
			}
			for _, c := range t.Consumers {
				td.Consumers = append(td.Consumers, ConsumerDoc{Group: c.Group, Concurrency: c.Concurrency,
					MaxAttempts: c.MaxAttempts, Timeout: durationDoc(c.Timeout), DeadLetter: c.DeadLetter})
			}
		}
		for _, j := range s.Jobs {
			jd := jobs[j.Name]
			if jd == nil {
				jd = &JobDoc{Name: j.Name}
				jobs[j.Name] = jd
			}
			if jd.Payload == "" {
				jd.Payload = b.ref(j.Payload)
			}
			jd.Queue = orDefault(jd.Queue, j.Queue)
			jd.Priority = max(jd.Priority, j.Priority)
			jd.MaxAttempts = max(jd.MaxAttempts, j.MaxAttempts)
			if j.Handled {
				jd.Handled, jd.Timeout = true, durationDoc(j.Timeout)
			}
			for _, sc := range j.Schedules {
				jd.Schedules = append(jd.Schedules, ScheduleDoc{Name: sc.Name, Schedule: sc.Schedule, CatchUp: sc.CatchUp, Overlap: sc.Overlap})
			}
		}
		for _, e := range s.Events {
			name := b.ref(e.Type)
			ed := events[name]
			if ed == nil {
				ed = &EventDoc{Type: name}
				events[name] = ed
			}
			for _, sub := range e.Subscribers {
				ed.Subscribers = append(ed.Subscribers, SubscriberDoc{Name: sub.Name, Async: sub.Async, AfterCommit: sub.AfterCommit})
			}
		}
	}
	sort.Slice(d.RPC, func(i, j int) bool {
		if d.RPC[i].Service != d.RPC[j].Service {
			return d.RPC[i].Service < d.RPC[j].Service
		}
		return d.RPC[i].Method < d.RPC[j].Method
	})
	for _, k := range sortedKeys(topics) {
		t := topics[k]
		sort.Slice(t.Consumers, func(i, j int) bool { return t.Consumers[i].Group < t.Consumers[j].Group })
		d.Topics = append(d.Topics, *t)
	}
	for _, k := range sortedKeys(jobs) {
		j := jobs[k]
		sort.Slice(j.Schedules, func(a, c int) bool { return j.Schedules[a].Name < j.Schedules[c].Name })
		d.Jobs = append(d.Jobs, *j)
	}
	for _, k := range sortedKeys(events) {
		d.Events = append(d.Events, *events[k])
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ref is the descriptor type of a message: Go types are registered like
// HTTP bodies; an interface (an event subscribed to by interface) is named.
func (b *descBuilder) ref(r graft.TypeRef) string {
	switch {
	case r.Shape != "":
		return r.Shape
	case r.Go == nil:
		return "any"
	case r.Go.Kind() == reflect.Interface && r.Go.NumMethod() > 0:
		return sanitize(typeLabel(r.Go))
	}
	return b.typeRef(r.Go)
}

// shape registers a type its owner describes (a protobuf message).
func (b *descBuilder) shape(sh graft.TypeShape) {
	if _, ok := b.types[sh.Name]; ok {
		return
	}
	td := &TypeDoc{Name: sh.Name, Go: sh.Go, Doc: sh.Doc, Fields: []FieldDoc{}}
	for _, f := range sh.Fields {
		t := f.Type
		if f.List {
			t = "[]" + t
		}
		td.Fields = append(td.Fields, FieldDoc{Name: f.Name, Type: t, Nullable: f.Optional, Enum: f.Enum, Doc: strings.TrimSpace(f.Doc)})
	}
	b.types[sh.Name] = td
}
