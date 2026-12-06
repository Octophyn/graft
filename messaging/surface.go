package messaging

import (
	"reflect"
	"sort"
	"sync"

	"github.com/Octophyn/graft"
)

// The topics of the service, for the API descriptor (graft.api.json, Graft
// Docs, graft api check): every topic declared with NewTopic, its message type
// and codec, and the consumer groups subscribed in this application.

// ShapeDescriber is implemented by codecs whose message type is better
// described by its schema than by Go reflection (protobuf): the type's name
// and the shapes it uses.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type ShapeDescriber interface {
	DescribeShape() (name string, shapes []graft.TypeShape)
}

type declaredTopic struct {
	name, contentType, dlq string
	version                int
	message                graft.TypeRef
	shapes                 []graft.TypeShape
}

var (
	topicsMu sync.Mutex
	topics   = map[string]declaredTopic{}
)

// declareTopic records a topic for the descriptor; the first declaration of
// a name wins (a topic is normally declared once, as a package variable).
func declareTopic[T any](t Topic[T]) {
	dt := declaredTopic{name: t.name, contentType: t.codec.ContentType(), dlq: t.DLQ(), version: t.version,
		message: graft.TypeRef{Go: reflect.TypeFor[T]()}}
	if sd, ok := any(t.codec).(ShapeDescriber); ok {
		name, shapes := sd.DescribeShape()
		dt.message, dt.shapes = graft.TypeRef{Shape: name}, shapes
	}
	topicsMu.Lock()
	defer topicsMu.Unlock()
	if _, ok := topics[t.name]; !ok {
		topics[t.name] = dt
	}
}

// catalog reports the topics; the module supplies it, so the topics appear
// even in a service that only publishes.
type catalog struct {
	mu        sync.Mutex
	consumers *Consumers
}

func (c *catalog) setConsumers(cs *Consumers) {
	c.mu.Lock()
	c.consumers = cs
	c.mu.Unlock()
}

// Surface implements graft.SurfaceDescriber.
func (c *catalog) Surface() graft.Surface {
	byTopic := map[string][]graft.ConsumerInfo{}
	c.mu.Lock()
	cs := c.consumers
	c.mu.Unlock()
	if cs != nil {
		cs.mu.Lock()
		for _, r := range cs.regs {
			byTopic[r.topic] = append(byTopic[r.topic], graft.ConsumerInfo{Group: r.group, Concurrency: r.opts.concurrency,
				MaxAttempts: r.opts.maxAttempts, Timeout: r.opts.timeout, DeadLetter: !r.opts.noDLQ})
		}
		cs.mu.Unlock()
	}
	topicsMu.Lock()
	defer topicsMu.Unlock()
	var s graft.Surface
	names := make([]string, 0, len(topics))
	for n := range topics {
		names = append(names, n)
	}
	for n := range byTopic {
		if _, ok := topics[n]; !ok {
			names = append(names, n) // consumed through a Topic built some other way
		}
	}
	sort.Strings(names)
	for _, n := range names {
		dt := topics[n]
		ti := graft.TopicInfo{Name: n, Message: dt.message, ContentType: dt.contentType, Version: dt.version,
			DeadLetter: dt.dlq, Consumers: byTopic[n]}
		s.Topics = append(s.Topics, ti)
		s.Shapes = append(s.Shapes, dt.shapes...)
	}
	return s
}
