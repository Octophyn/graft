package e2e

// The response types Graft ships, so handlers do not hand-roll them.
//
//   - web.Created / web.Accepted set the status and Location / Content-Location.
//   - web.OffsetPage and web.CursorPage are the two pagination shapes; they add
//     Link and X-Total-Count headers and document themselves in Graft Docs.
//   - web.CSV, web.File, web.Redirect, web.Text, web.Raw, web.Stream cover the
//     other common bodies; web.Cached / web.WithHeaders decorate any of them.
//   - web.SortKeys turns "name,-id" into allow-listed sort keys.
//   - Router.RegisterEncoder / UseFilter / UseErrorMapper are the
//     extension points.
//
// (responses.go above shows the same idea written by hand with web.Responder,
// which stays available for anything not covered here.)

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// Gadget is a row of the paging samples.
type Gadget struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

var gadgets = func() []Gadget {
	g := make([]Gadget, 57)
	for i := range g {
		g[i] = Gadget{ID: i + 1, Name: fmt.Sprintf("gadget-%02d", i+1)}
	}
	return g
}()

// OffsetReq is the request of the offset-paging sample.
type OffsetReq struct {
	Page web.Query[int]
	Size web.Query[int]
	Sort web.Query[string]
}

func (r *OffsetReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Page).Default(1).Min(1).Doc("Page number, from 1"),
		web.QueryParam(&r.Size).Default(10).Range(1, 50).Doc("Rows per page"),
		web.QueryParam(&r.Sort).Doc("Sort fields, e.g. name,-id (allowed: id, name)"),
	}
}

// CursorReq is the request of the cursor-paging sample.
type CursorReq struct {
	Cursor web.Query[string]
	Limit  web.Query[int]
}

func (r *CursorReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Cursor).Doc("Opaque cursor from the previous page"),
		web.QueryParam(&r.Limit).Default(10).Range(1, 50).Doc("Rows per page"),
	}
}

// BuiltinResponsesModule registers the samples.
func BuiltinResponsesModule() graft.Module {
	codec := web.NewCursorCodec([]byte("e2e-cursor-secret")) // signed: clients cannot forge cursors
	return graft.NewModule("samples-builtin-responses",
		graft.Invoke(func(r *web.Router) {
			api := r.Group("/api/v1/samples/builtin")
			tags := []string{"samples"}

			web.Post(api, "/created", web.Endpoint[web.Empty, web.Created[Gadget]]{
				Name: "samples.created", Summary: "web.Created: 201 plus a Location header", Tags: tags,
				Run: func(context.Context, web.Empty) (web.Created[Gadget], error) {
					g := Gadget{ID: 100, Name: "new-gadget"}
					return web.Created[Gadget]{Body: g, Location: fmt.Sprintf("/api/v1/samples/builtin/gadgets/%d", g.ID)}, nil
				},
			})

			web.Post(api, "/accepted", web.Endpoint[web.Empty, web.Accepted[map[string]string]]{
				Name: "samples.accepted_job", Summary: "web.Accepted: 202 for work that continues", Tags: tags,
				Run: func(context.Context, web.Empty) (web.Accepted[map[string]string], error) {
					return web.Accepted[map[string]string]{Body: map[string]string{"state": "queued"}, StatusURL: "/api/v1/samples/builtin/jobs/1"}, nil
				},
			})

			web.Get(api, "/gadgets", web.Endpoint[OffsetReq, web.OffsetPage[Gadget]]{
				Name: "samples.page_offset", Summary: "web.OffsetPage: page, size, total, Link headers", Tags: tags,
				Run: func(_ context.Context, in OffsetReq) (web.OffsetPage[Gadget], error) {
					q := web.NewOffset(in.Page.Value, in.Size.Value)
					keys, err := web.SortKeys(in.Sort.Value, "id", "name")
					if err != nil {
						return web.OffsetPage[Gadget]{}, err
					}
					rows := append([]Gadget(nil), gadgets...)
					if len(keys) > 0 && keys[0].Desc { // a real app maps keys to ORDER BY columns
						for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
							rows[i], rows[j] = rows[j], rows[i]
						}
					}
					lo := min(q.Offset(), len(rows))
					hi := min(lo+q.Limit(), len(rows))
					return web.NewOffsetPage(rows[lo:hi], q, int64(len(rows))), nil
				},
			})

			web.Get(api, "/gadgets/stream", web.Endpoint[CursorReq, web.CursorPage[Gadget]]{
				Name: "samples.page_cursor", Summary: "web.CursorPage: opaque signed cursors", Tags: tags,
				Run: func(_ context.Context, in CursorReq) (web.CursorPage[Gadget], error) {
					q := web.NewCursor(in.Cursor.Value, in.Limit.Value)
					var afterID int
					if _, err := codec.Decode(q.After, &afterID); err != nil {
						return web.CursorPage[Gadget]{}, err // 400 INVALID_CURSOR
					}
					var rows []Gadget // "WHERE id > afterID ORDER BY id LIMIT q.FetchLimit()"
					for _, g := range gadgets {
						if g.ID > afterID && len(rows) < q.FetchLimit() {
							rows = append(rows, g)
						}
					}
					return web.NewCursorPage(rows, q, func(last Gadget) (string, error) { return codec.Encode(last.ID) })
				},
			})

			web.Get(api, "/export.csv", web.Endpoint[web.Empty, web.CSV]{
				Name: "samples.builtin_csv", Summary: "web.CSV: a download with a header row", Tags: tags,
				Run: func(context.Context, web.Empty) (web.CSV, error) {
					rows := make([][]string, 0, len(gadgets))
					for _, g := range gadgets[:3] {
						rows = append(rows, []string{fmt.Sprint(g.ID), g.Name})
					}
					return web.CSV{Filename: "gadgets.csv", Header: []string{"id", "name"}, Rows: rows}, nil
				},
			})

			web.Get(api, "/download", web.Endpoint[web.Empty, web.File]{
				Name: "samples.builtin_file", Summary: "web.File: Range, ETag and a safe download name", Tags: tags,
				Run: func(context.Context, web.Empty) (web.File, error) {
					return web.File{Content: strings.NewReader("hello from a file\n"), Name: "hello.txt", ETag: `"v1"`}, nil
				},
			})

			web.Get(api, "/go", web.Endpoint[web.Empty, web.Redirect]{
				Name: "samples.builtin_redirect", Summary: "web.SeeOther: a 303 redirect", Tags: tags,
				Status: http.StatusSeeOther, // documents the redirect status this endpoint returns
				Run: func(context.Context, web.Empty) (web.Redirect, error) {
					return web.SeeOther("/api/v1/samples/builtin/gadgets"), nil
				},
			})

			web.Get(api, "/cached", web.Endpoint[web.Empty, web.Decorated[Gadget]]{
				Name: "samples.builtin_cached", Summary: "web.Cached: Cache-Control, ETag and 304", Tags: tags,
				Run: func(context.Context, web.Empty) (web.Decorated[Gadget], error) {
					return web.Cached(gadgets[0], time.Minute, `"gadget-1-v1"`), nil
				},
			})
		}),
	)
}
