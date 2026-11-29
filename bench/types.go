// Package bench compares Graft with other Go web frameworks doing the same work.
//
// Every framework serves the same four endpoints and must give the same answers
// (TestFrameworksAgree checks it), so what is measured is the framework, not
// differences in what the handlers do:
//
//	hello   GET  /hello                   a fixed JSON document
//	param   GET  /users/{id}              path parameter -> JSON
//	typed   GET  /users/{id}?limit=10     path (int), query (int, 1..100, default 20), header -> JSON
//	order   POST /users/{id}/orders       path + JSON body validated (name 2..50, email, qty 1..100, <=5 tags) -> JSON
//
// Each framework uses its own idiomatic way of doing it (Gin and Echo bind and
// validate with struct tags and go-playground/validator; the standard library
// and chi are hand-written; Graft declares rules in Fields() and uses code from
// graft generate).
package bench

import "github.com/Octophyn/graft/web"

// Greeting is the hello response.
type Greeting struct {
	Message string `json:"message"`
}

// User is the param and typed response.
type User struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Limit int    `json:"limit"`
	Trace string `json:"trace,omitempty"`
}

// OrderBody is validated by every framework in its own way.
type OrderBody struct {
	Name  string   `json:"name" binding:"required,min=2,max=50" validate:"required,min=2,max=50"`
	Email string   `json:"email" binding:"required,email" validate:"required,email"`
	Qty   int      `json:"qty" binding:"gte=1,lte=100" validate:"gte=1,lte=100"`
	Tags  []string `json:"tags" binding:"max=5" validate:"max=5"`
}

// Fields declares the rules for Graft.
func (b *OrderBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Name).Required().MinLen(2).MaxLen(50),
		web.Field(&b.Email).Required().Email(),
		web.Field(&b.Qty).Range(1, 100),
		web.Field(&b.Tags).MaxLen(5),
	}
}

// OrderResult is the order response.
type OrderResult struct {
	UserID int    `json:"user_id"`
	Name   string `json:"name"`
	Qty    int    `json:"qty"`
	Tags   int    `json:"tags"`
}

// UserReq is the param request (Graft).
type UserReq struct{ ID web.Path[int] }

// Fields declares the rules.
func (r *UserReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

// TypedReq is the typed request (Graft).
type TypedReq struct {
	ID    web.Path[int]
	Limit web.Query[int]
	Trace web.Header[string]
}

// Fields declares the rules.
func (r *TypedReq) Fields() []web.Decl {
	return []web.Decl{
		web.PathParam(&r.ID).Min(1),
		web.QueryParam(&r.Limit).Default(20).Range(1, 100),
		web.HeaderParam(&r.Trace).Name("X-Trace").MaxLen(64),
	}
}

// OrderReq is the order request (Graft).
type OrderReq struct {
	ID   web.Path[int]
	Body web.Body[OrderBody]
}

// Fields declares the rules.
func (r *OrderReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }
