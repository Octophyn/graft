// Package codegentest holds request types that exercise every feature of
// `graft generate`. Its graft_gen.go is generated, and the conformance test
// proves the generated binders and validators behave exactly like the
// reflective ones.
package codegentest

import (
	"net"
	"time"

	"github.com/Octophyn/graft/web"
)

// Port is a defined integer type: parsed as int, stored as Port.
type Port int

// Level is a defined string type used as an enum.
type Level string

// Tags is a defined slice type.
type Tags []string

// ParamsReq covers every parameter wrapper and scalar kind.
type ParamsReq struct {
	ID       web.Path[int]        // the path id
	Limit    web.Query[int]       // page size
	Kind     web.Query[string]    // enum
	Labels   web.Query[[]string]  // repeated or comma separated
	Since    web.Query[time.Time] // optional timestamp
	Timeout  web.Query[time.Duration]
	Verbose  web.Query[bool]
	Page     web.Query[*int]
	Port     web.Query[Port]
	Ratio    web.Query[float64]
	Small    web.Query[uint8]
	Level    web.Query[Level]
	Named    web.Query[Tags]
	Ints     web.Query[[]int]
	TraceID  web.Header[string]
	Session  web.Cookie[string]
	Optional web.Query[string]
}

func (r *ParamsReq) Fields() []web.Decl {
	return []web.Decl{
		web.PathParam(&r.ID).Min(1).Doc("Path parameter"),
		web.QueryParam(&r.Limit).Default(20).Range(1, 100),
		web.QueryParam(&r.Kind).Default("a").OneOf("a", "b", "c"),
		web.QueryParam(&r.Labels).MaxLen(3),
		web.QueryParam(&r.Timeout).Default(5 * time.Second).Max(time.Minute),
		web.QueryParam(&r.Port).Range(1024, 65535),
		web.QueryParam(&r.Ratio).Range(0, 1),
		web.QueryParam(&r.Small).Max(200),
		web.QueryParam(&r.Level).OneOf(Low, High),
		web.QueryParam(&r.Named).MinLen(1),
		web.QueryParam(&r.Ints).MaxLen(2),
		web.HeaderParam(&r.TraceID).Name("X-Trace-Id").Required().MinLen(3),
		web.CookieParam(&r.Session).MaxLen(8),
		web.QueryParam(&r.Optional).Email(),
	}
}

// Enum values for Level.
const (
	Low  Level = "low"
	High Level = "high"
)

// Customer is nested inside bodies.
type Customer struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (c *Customer) Fields() []web.Decl {
	return []web.Decl{web.Field(&c.Name).Required().MinLen(2), web.Field(&c.Email).Required().Email()}
}

// Item is validated per slice element.
type Item struct {
	SKU string `json:"sku"`
	Qty int    `json:"qty"`
}

func (i *Item) Fields() []web.Decl {
	return []web.Decl{web.Field(&i.SKU).Required(), web.Field(&i.Qty).Range(1, 10)}
}

// Address is optional (a pointer in bodies).
type Address struct {
	City string `json:"city"`
	Zip  string `json:"zip"`
}

func (a *Address) Fields() []web.Decl {
	return []web.Decl{web.Field(&a.City).Required(), web.Field(&a.Zip).MaxLen(5)}
}

// Node refers to itself: recursion is validated one level deep.
type Node struct {
	Name  string `json:"name"`
	Child *Node  `json:"child"`
}

func (n *Node) Fields() []web.Decl { return []web.Decl{web.Field(&n.Name).Required()} }

// CreateBody covers body rules, nesting, pointers and formats.
type CreateBody struct {
	Customer Customer          `json:"customer"`
	Items    []Item            `json:"items"`
	ItemPtrs []*Item           `json:"item_ptrs"`
	Home     *Address          `json:"home"`
	Website  string            `json:"website"`
	Ref      string            `json:"ref"`
	Nick     string            `json:"nick"`
	Role     string            `json:"role"`
	Count    int               `json:"count"`
	Extra    *int              `json:"extra"`
	Active   bool              `json:"active"`
	Tags     []string          `json:"tags"`
	Meta     map[string]string `json:"meta"`
	When     time.Time         `json:"when"`
	Level    Level             `json:"level"`
	Ignored  string            `json:"-"`
}

func (b *CreateBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Items).MinLen(1).MaxLen(3),
		web.Field(&b.Website).URL(),
		web.Field(&b.Ref).UUID(),
		web.Field(&b.Nick).MinLen(3),
		web.Field(&b.Role).OneOf("admin", "user"),
		web.Field(&b.Count).Min(1),
		web.Field(&b.Extra).Required(),
		web.Field(&b.Tags).MaxLen(2),
		web.Field(&b.Meta).MinLen(1),
		web.Field(&b.When).Required(),
		web.Field(&b.Home).Required(),
		web.Field(&b.Level).OneOf(Low, High),
	}
}

// CreateReq mixes a body with parameters.
type CreateReq struct {
	Body   web.Body[CreateBody]
	Org    web.Query[*string]
	Tenant web.Header[string]
}

func (r *CreateReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Org).Doc("Optional organisation"),
		web.HeaderParam(&r.Tenant).Name("X-Tenant").MaxLen(8),
	}
}

// TreeReq has a recursive body type, which stays on the reflective path.
type TreeReq struct {
	Body web.Body[Node]
}

// ListBodyReq has a slice as its body.
type ListBodyReq struct {
	Body web.Body[[]Item]
}

// NoRulesBody has no Fields() at all.
type NoRulesBody struct {
	Note string `json:"note"`
	N    int    `json:"n"`
}

// NoRulesReq needs binding but no validation.
type NoRulesReq struct {
	Body web.Body[NoRulesBody]
	Q    web.Query[string]
}

// ---- types the generator must leave on the reflective path

// helperDecls makes Fields() un-analysable: the generator cannot follow it.
func helperDecls(r *WeirdReq) []web.Decl { return []web.Decl{web.QueryParam(&r.Q).MinLen(2)} }

// WeirdReq declares its rules through a helper function.
type WeirdReq struct {
	Q web.Query[string]
}

func (r *WeirdReq) Fields() []web.Decl {
	ds := helperDecls(r)
	return ds
}

// ForeignBody has a field of a type from another package.
type ForeignBody struct {
	Addr net.IP `json:"addr"`
}

// ForeignReq uses it.
type ForeignReq struct {
	Body web.Body[ForeignBody]
}

// SmallReq is the common case: a path id and a bounded page size.
type SmallReq struct {
	ID    web.Path[int]
	Limit web.Query[int]
}

func (r *SmallReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.ID).Min(1), web.QueryParam(&r.Limit).Default(20).Range(1, 100)}
}

// Res is the shared response.
type Res struct {
	OK bool `json:"ok"`
}

// FormReq has a web.Form body and parameters.
type FormReq struct {
	ID   web.Path[int]
	Form web.Form[FormBody]
}

// FormBody is the form of FormReq.
type FormBody struct {
	Name    string
	Count   int
	Ratio   *float64
	Tags    []string
	Ints    []int
	Wait    time.Duration
	Label   string `json:"display_label"`
	Skipped string `json:"-"`
	Doc     web.Upload
	Maybe   *web.Upload
	Pages   []web.Upload
}

func (f *FormBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&f.Name).Required().MaxLen(5),
		web.Field(&f.Count).Range(0, 10),
		web.Field(&f.Tags).MaxLen(2),
		web.Field(&f.Doc).Required(),
		web.Field(&f.Pages).MaxLen(2),
	}
}

// StreamReq has a streamed multipart body.
type StreamReq struct {
	ID   web.Path[int]
	Body web.Multipart
}
