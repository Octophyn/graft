package web

import (
	"reflect"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

type surfOrder struct {
	ID    int64 `json:"id"`
	Total int   `json:"total"`
}

type surfEvent interface{ Happened() }

// Surfaces from several components merge: a topic declared by one and
// consumed by another is one topic; a job from the registry, the worker and
// the scheduler is one job; Go types share the catalogue with HTTP bodies and
// shapes are registered as given.
func TestDescriptorMergesSurfaces(t *testing.T) {
	d := &Docs{router: NewRouter(), app: AppDoc{Name: "svc"}}
	notFound := &errs.Error{Code: "ORDER_NOT_FOUND", Message: "no such order", HTTPStatus: 404}
	order := graft.TypeRef{Go: reflect.TypeFor[surfOrder]()}
	d.surfaces = func() []graft.Surface {
		return []graft.Surface{
			{Topics: []graft.TopicInfo{{Name: "orders", Message: order, ContentType: "application/json", Version: 2, DeadLetter: "orders.dlq"}},
				Jobs: []graft.JobInfo{{Name: "receipt", Payload: order, Queue: "mail", MaxAttempts: 5}}},
			{Topics: []graft.TopicInfo{{Name: "orders", Consumers: []graft.ConsumerInfo{{Group: "b"}, {Group: "a", DeadLetter: true}}}},
				Jobs: []graft.JobInfo{{Name: "receipt", Handled: true, Timeout: time.Minute},
					{Name: "receipt", Schedules: []graft.ScheduleInfo{{Name: "nightly", Schedule: "0 2 * * *", CatchUp: "latest"}}}}},
			{RPC: []graft.RPCMethodInfo{{Service: "shop.v1.Orders", Method: "Get", Stream: "unary",
				Request: graft.TypeRef{Shape: "shop.v1.GetOrder"}, Response: graft.TypeRef{Shape: "shop.v1.Order"},
				Authenticated: true, Scopes: []string{"orders:read"}, Tenant: "required", Errors: []*errs.Error{notFound}}},
				Shapes: []graft.TypeShape{{Name: "shop.v1.GetOrder", Fields: []graft.ShapeField{{Name: "id", Type: "int64"}}},
					{Name: "shop.v1.Order", Fields: []graft.ShapeField{{Name: "lines", Type: "shop.v1.Line", List: true}, {Name: "note", Type: "string", Optional: true}}}}},
			{Events: []graft.EventInfo{{Type: graft.TypeRef{Go: reflect.TypeFor[surfEvent]()}, Subscribers: []graft.SubscriberInfo{{Name: "audit", Async: true}}}}},
		}
	}
	desc := d.Descriptor()
	if len(desc.Topics) != 1 {
		t.Fatalf("topics: %+v", desc.Topics)
	}
	tp := desc.Topics[0]
	if tp.Message != "surfOrder" || tp.Version != 2 || tp.DeadLetter != "orders.dlq" || len(tp.Consumers) != 2 || tp.Consumers[0].Group != "a" {
		t.Errorf("topic merged, consumers sorted: %+v", tp)
	}
	if desc.Types["surfOrder"] == nil || len(desc.Types["surfOrder"].Fields) != 2 {
		t.Errorf("the message type is catalogued: %+v", desc.Types["surfOrder"])
	}
	j := desc.Jobs[0]
	if len(desc.Jobs) != 1 || j.Payload != "surfOrder" || j.Queue != "mail" || j.MaxAttempts != 5 || !j.Handled || j.Timeout != "1m0s" ||
		len(j.Schedules) != 1 || j.Schedules[0].CatchUp != "latest" {
		t.Errorf("job merged: %+v", desc.Jobs)
	}
	m := desc.RPC[0]
	if m.Request != "shop.v1.GetOrder" || m.Auth == nil || m.Auth.Scopes[0] != "orders:read" || m.Tenant != "required" || m.Errors[0] != "ORDER_NOT_FOUND" {
		t.Errorf("rpc: %+v", m)
	}
	if o := desc.Types["shop.v1.Order"]; o == nil || o.Fields[0].Type != "[]shop.v1.Line" || !o.Fields[1].Nullable {
		t.Errorf("shape: %+v", o)
	}
	var nf *ErrorDoc
	for i := range desc.Errors {
		if desc.Errors[i].Code == "ORDER_NOT_FOUND" {
			nf = &desc.Errors[i]
		}
	}
	if nf == nil || nf.Status != 404 || nf.Endpoints[0] != "rpc:shop.v1.Orders/Get" {
		t.Errorf("the method's errors join the catalogue: %+v", nf)
	}
	if len(desc.Events) != 1 || desc.Events[0].Type != "surfEvent" || !desc.Events[0].Subscribers[0].Async {
		t.Errorf("an event subscribed by interface is named: %+v", desc.Events)
	}

	async := BuildAsyncAPI(desc)
	ops := async["operations"].(map[string]any)
	if _, ok := ops["orders_a_receive"]; !ok || len(ops) != 2 {
		t.Errorf("a receive operation per group, no send for a consumed topic: %v", ops)
	}
	if BuildAsyncAPI(&Descriptor{}) != nil {
		t.Error("no topics, no AsyncAPI document")
	}
}
