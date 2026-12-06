package graft

import (
	"reflect"
	"time"

	"github.com/Octophyn/graft/errs"
)

// A service is more than its HTTP routes: gRPC methods, the topics it
// publishes and consumes, its jobs and schedules, the events passed between
// its parts. Components that own such contracts implement SurfaceDescriber,
// and the API descriptor (graft.api.json, Graft Docs, graft api check) lists
// them next to the HTTP endpoints. The modules that own each protocol
// implement it; applications do not need to.

// SurfaceDescriber is implemented by components that expose contracts other
// than HTTP endpoints.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type SurfaceDescriber interface {
	Surface() Surface
}

// Surface is the part of a service's contract a component owns. Entries with
// the same name from several components (a topic declared in one package and
// consumed in another; a job handled by the worker and fired by the
// scheduler) are merged.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type Surface struct {
	RPC    []RPCMethodInfo
	Topics []TopicInfo
	Jobs   []JobInfo
	Events []EventInfo
	// Shapes are message types described by their owner rather than by Go
	// reflection (protobuf messages), referred to by TypeRef.Shape.
	Shapes []TypeShape
}

// TypeRef names the type of a message: a Go type, described like an HTTP
// body, or a shape the component describes itself.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type TypeRef struct {
	Go    reflect.Type // nil when Shape is set
	Shape string       // the Name of a TypeShape in Surface.Shapes
}

// TypeShape is a message type described by its owner.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type TypeShape struct {
	Name   string // fully qualified, e.g. "users.v1.GetUserRequest"
	Go     string // the Go type, when there is one
	Doc    string
	Fields []ShapeField
}

// ShapeField is one field of a TypeShape.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type ShapeField struct {
	Name string
	// Type is a scalar ("string", "int64", "bool", "bytes", "double", "time",
	// "duration", "any"), "map[K]V", or the Name of another TypeShape.
	Type     string
	List     bool
	Optional bool // presence is tracked: absent and zero differ
	Enum     []string
	Doc      string
}

// RPCMethodInfo is one gRPC method.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type RPCMethodInfo struct {
	Service  string // "users.v1.Users"
	Method   string // "GetUser"
	Stream   string // unary | server | client | bidi
	Summary  string
	Request  TypeRef
	Response TypeRef
	// Access: Public is deliberately open; Authenticated needs a caller
	// (holding every one of Scopes and Roles, one of ScopesAny and RolesAny,
	// authenticated by one of Sources when set); neither leaves it to the guard.
	Public        bool
	Authenticated bool
	Scopes        []string
	ScopesAny     []string
	Roles         []string
	RolesAny      []string
	Sources       []string
	Tenant        string // required | optional | none; empty = the application default
	Timeout       time.Duration
	Errors        []*errs.Error // the typed errors it declares
}

// TopicInfo is a message topic: what is published on it and who consumes it.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type TopicInfo struct {
	Name        string
	Message     TypeRef
	ContentType string // the codec's, e.g. application/json
	Version     int    // the schema version stamped on each message
	DeadLetter  string // the dead-letter topic
	Consumers   []ConsumerInfo
}

// ConsumerInfo is one consumer group of a topic in this service.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type ConsumerInfo struct {
	Group       string
	Concurrency int
	MaxAttempts int
	Timeout     time.Duration
	DeadLetter  bool // exhausted messages go to the dead-letter topic
}

// JobInfo is a background job: its payload, how it is run and when it is
// fired by a schedule.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type JobInfo struct {
	Name        string
	Payload     TypeRef
	Queue       string
	Priority    int
	MaxAttempts int // 0: the queue's default
	Handled     bool
	Timeout     time.Duration // of each run, when handled here
	Schedules   []ScheduleInfo
}

// ScheduleInfo is a schedule that enqueues a job.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type ScheduleInfo struct {
	Name     string
	Schedule string // a cron expression, "every 5m" or "fixed delay 5m"
	CatchUp  string // "" (missed ticks are skipped), "latest" or "all (up to N)"
	Overlap  bool
}

// EventInfo is an in-process event type and its subscribers.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type EventInfo struct {
	Type        TypeRef
	Subscribers []SubscriberInfo
}

// SubscriberInfo is one subscriber of an event.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
type SubscriberInfo struct {
	Name        string
	Async       bool
	AfterCommit bool
}

// Surfaces collects the surfaces of every SurfaceDescriber component.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
func (a *App) Surfaces() []Surface {
	var out []Surface
	for _, inst := range a.container.Instances() {
		if d, ok := inst.(SurfaceDescriber); ok {
			out = append(out, d.Surface())
		}
	}
	return out
}
