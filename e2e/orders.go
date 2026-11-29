package e2e

// Request bodies and validation.
//
//   - A request has at most one web.Body[T]; T declares its own rules in
//     Fields(), as do nested types. Nested structs and slices of structs are
//     validated automatically and reported as "items[1].qty".
//   - A request can mix parameters (here a header) with a JSON body.
//   - Validate() on the request adds cross-field rules.
//   - Fails documents typed errors; Responses documents extra responses.
//   - StrictJSON rejects unknown body fields; Status sets the success code.

import (
	"context"
	"fmt"
	"sync"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

var (
	ErrOrderNotFound = errs.NotFound("ORDER_NOT_FOUND", "order not found")
	ErrOrderClosed   = errs.Conflict("ORDER_CLOSED", "order can no longer be changed")
)

type Customer struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (c *Customer) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&c.Name).Required().MinLen(2).Example("Ada"),
		web.Field(&c.Email).Required().Email().Example("ada@example.com"),
	}
}

type OrderItem struct {
	SKU string `json:"sku"`
	Qty int    `json:"qty"`
}

func (i *OrderItem) Fields() []web.Decl {
	return []web.Decl{web.Field(&i.SKU).Required().Example("BOOK-1"), web.Field(&i.Qty).Range(1, 10).Example(2)}
}

// Order is an order as stored and returned.
type Order struct {
	ID       int         `json:"id"`
	Customer Customer    `json:"customer"`
	Items    []OrderItem `json:"items"`
	Coupon   *string     `json:"coupon,omitempty"`
	Status   string      `json:"status"`
}

func (o *Order) Fields() []web.Decl {
	return []web.Decl{web.Field(&o.Status).OneOf("open", "shipped", "cancelled").Doc("Order lifecycle state")}
}

type CreateOrderBody struct {
	Customer Customer    `json:"customer"`
	Items    []OrderItem `json:"items"`
	Coupon   *string     `json:"coupon"`
}

func (b *CreateOrderBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Items).MinLen(1).MaxLen(20).Doc("1 to 20 line items"),
		web.Field(&b.Coupon).MaxLen(12).Doc("Optional coupon code"),
	}
}

type CreateOrderReq struct {
	Body web.Body[CreateOrderBody]
	Key  web.Header[string]
}

func (r *CreateOrderReq) Fields() []web.Decl {
	return []web.Decl{web.HeaderParam(&r.Key).Name("Idempotency-Key").Doc("Optional; a repeat returns the first order")}
}

// Validate runs after the typed rules pass: cross-field business rules.
func (r *CreateOrderReq) Validate() error {
	total := 0
	for _, it := range r.Body.Value.Items {
		total += it.Qty
	}
	if total > 50 {
		return errs.Unprocessable("ORDER_TOO_LARGE", fmt.Sprintf("an order may hold at most 50 units, got %d", total))
	}
	return nil
}

type OrderIDReq struct{ ID web.Path[int] }

func (r *OrderIDReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

type StatusBody struct {
	Status string `json:"status"`
}

func (b *StatusBody) Fields() []web.Decl {
	return []web.Decl{web.Field(&b.Status).Required().OneOf("shipped", "cancelled")}
}

type SetStatusReq struct {
	ID   web.Path[int]
	Body web.Body[StatusBody]
}

func (r *SetStatusReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

type ReplaceCustomerReq struct {
	ID   web.Path[int]
	Body web.Body[Customer]
}

func (r *ReplaceCustomerReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

type orderStore struct {
	mu   sync.Mutex
	next int
	byID map[int]*Order
	keys map[string]int
}

func newOrderStore() *orderStore {
	return &orderStore{next: 1, byID: map[int]*Order{}, keys: map[string]int{}}
}

func OrdersModule() graft.Module {
	return graft.NewModule("samples-orders",
		graft.Provide(newOrderStore),
		graft.Invoke(func(r *web.Router, s *orderStore) {
			api := r.Group("/api/v1/samples")

			web.Post(api, "/orders", web.Endpoint[CreateOrderReq, Order]{
				Name: "orders.create", Summary: "Create an order", Tags: []string{"orders"}, Status: 201,
				Run: func(_ context.Context, in CreateOrderReq) (Order, error) {
					s.mu.Lock()
					defer s.mu.Unlock()
					if id, ok := s.keys[in.Key.Value]; ok && in.Key.Set {
						return *s.byID[id], nil
					}
					b := in.Body.Value
					o := &Order{ID: s.next, Customer: b.Customer, Items: b.Items, Coupon: b.Coupon, Status: "open"}
					s.byID[o.ID] = o
					s.next++
					if in.Key.Set {
						s.keys[in.Key.Value] = o.ID
					}
					return *o, nil
				},
			})

			web.Get(api, "/orders/{id}", web.Endpoint[OrderIDReq, Order]{
				Name: "orders.get", Tags: []string{"orders"}, Fails: []*errs.Error{ErrOrderNotFound},
				Run: func(_ context.Context, in OrderIDReq) (Order, error) {
					s.mu.Lock()
					defer s.mu.Unlock()
					o, ok := s.byID[in.ID.Value]
					if !ok {
						return Order{}, ErrOrderNotFound.With("id", in.ID.Value)
					}
					return *o, nil
				},
			})

			web.Patch(api, "/orders/{id}/status", web.Endpoint[SetStatusReq, Order]{
				Name: "orders.set_status", Summary: "Ship or cancel an order", Tags: []string{"orders"},
				Fails: []*errs.Error{ErrOrderNotFound, ErrOrderClosed}, StrictJSON: true,
				Run: func(_ context.Context, in SetStatusReq) (Order, error) {
					s.mu.Lock()
					defer s.mu.Unlock()
					o, ok := s.byID[in.ID.Value]
					if !ok {
						return Order{}, ErrOrderNotFound.With("id", in.ID.Value)
					}
					if o.Status != "open" {
						return Order{}, ErrOrderClosed.With("status", o.Status)
					}
					o.Status = in.Body.Value.Status
					return *o, nil
				},
			})

			web.Put(api, "/orders/{id}", web.Endpoint[ReplaceCustomerReq, Order]{
				Name: "orders.replace_customer", Tags: []string{"orders"},
				Fails: []*errs.Error{ErrOrderNotFound}, Idempotent: true,
				Run: func(_ context.Context, in ReplaceCustomerReq) (Order, error) {
					s.mu.Lock()
					defer s.mu.Unlock()
					o, ok := s.byID[in.ID.Value]
					if !ok {
						return Order{}, ErrOrderNotFound.With("id", in.ID.Value)
					}
					o.Customer = in.Body.Value
					return *o, nil
				},
			})
		}),
	)
}
