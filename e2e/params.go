package e2e

// Every way a request field can be bound.
//
// The wrapper type says where a value comes from: web.Path, web.Query,
// web.Header, web.Cookie. Wire names derive from the Go field name (snake_case
// for path/query/cookie, Header-Case for headers) and can be overridden with
// .Name(). Defaults, ranges, enums and docs are typed declarations; Query,
// Header and Cookie have a .Set flag telling whether the client sent them.
// Slices take repeated values or a comma list; time.Duration and time.Time
// parse natively.

import (
	"context"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

type ParamsReq struct {
	ID      web.Path[int]
	Page    web.Query[int]
	Kind    web.Query[string]
	Tags    web.Query[[]string]
	Since   web.Query[time.Time]
	Timeout web.Query[time.Duration]
	Verbose web.Query[bool]
	TraceID web.Header[string]
	Session web.Cookie[string]
}

func (r *ParamsReq) Fields() []web.Decl {
	return []web.Decl{
		web.PathParam(&r.ID).Min(1).Doc("Path parameter").Example(7),
		web.QueryParam(&r.Page).Default(1).Min(1).Doc("Defaults to 1"),
		web.QueryParam(&r.Kind).Default("a").OneOf("a", "b", "c").Doc("Enum, validated"),
		web.QueryParam(&r.Tags).MaxLen(5).Doc("Repeat (?tags=a&tags=b) or comma list (?tags=a,b)"),
		web.QueryParam(&r.Since).Doc("Optional RFC 3339 timestamp; Set says if it was sent").Example(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		web.QueryParam(&r.Timeout).Default(5 * time.Second).Max(time.Minute).Doc("Go duration, e.g. 1500ms"),
		web.QueryParam(&r.Verbose),
		web.HeaderParam(&r.TraceID).Name("X-Trace-Id").Doc("Request header"),
		web.CookieParam(&r.Session).Doc("Cookie"),
	}
}

type ParamsRes struct {
	ID       int      `json:"id"`
	Page     int      `json:"page"`
	Kind     string   `json:"kind"`
	Tags     []string `json:"tags"`
	Since    string   `json:"since,omitempty"`
	SinceSet bool     `json:"since_set"`
	Timeout  string   `json:"timeout"`
	Verbose  bool     `json:"verbose"`
	Trace    string   `json:"trace"`
	Session  string   `json:"session"`
}

func ParamsModule() graft.Module {
	return graft.NewModule("samples-params",
		graft.Invoke(func(r *web.Router) {
			api := r.Group("/api/v1/samples")
			web.Get(api, "/params/{id}", web.Endpoint[ParamsReq, ParamsRes]{
				Name: "samples.params", Summary: "Echo every kind of bound parameter", Tags: []string{"samples"},
				Run: func(_ context.Context, in ParamsReq) (ParamsRes, error) {
					out := ParamsRes{ID: in.ID.Value, Page: in.Page.Value, Kind: in.Kind.Value, Tags: in.Tags.Value,
						SinceSet: in.Since.Set, Timeout: in.Timeout.Value.String(), Verbose: in.Verbose.Value,
						Trace: in.TraceID.Value, Session: in.Session.Value}
					if in.Since.Set {
						out.Since = in.Since.Value.UTC().Format(time.RFC3339)
					}
					return out, nil
				},
			})
		}),
	)
}
