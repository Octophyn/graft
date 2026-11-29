package e2e

// Response shapes and endpoint behaviour. Every route here is a typed
// web.Endpoint; there are no raw handlers in Graft.
//
//   - web.Empty responses are 200 with a success envelope whose data is null.
//   - A response type implementing web.Responder controls the whole response
//     (plain text, redirect, CSV download, ...).
//   - Timeout puts a deadline on the handler's context; going over it is a
//     504 TIMEOUT failure envelope.
//   - Deprecated / Since show up in the docs.
//   - Middleware adds middleware to a single endpoint.
//   - A panicking handler becomes a generic 500; the stack is only logged.

import (
	"context"
	"encoding/csv"
	"net/http"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Text is a plain-text response.
type Text string

func (t Text) Respond(w http.ResponseWriter, _ *http.Request) error {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, err := w.Write([]byte(t))
	return err
}

// Redirect sends the client elsewhere.
type Redirect struct{ To string }

func (r Redirect) Respond(w http.ResponseWriter, req *http.Request) error {
	http.Redirect(w, req, r.To, http.StatusFound)
	return nil
}

// CSVDownload streams rows as an attachment.
type CSVDownload struct {
	Filename string
	Rows     [][]string
}

func (c CSVDownload) Respond(w http.ResponseWriter, _ *http.Request) error {
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", `attachment; filename="`+c.Filename+`"`)
	return csv.NewWriter(w).WriteAll(c.Rows)
}

type SlowReq struct{ Delay web.Query[time.Duration] }

func (r *SlowReq) Fields() []web.Decl {
	return []web.Decl{web.QueryParam(&r.Delay).Default(2 * time.Second).Doc("How long the handler works (the limit is 500ms)")}
}

var errTeapot = errs.New("TEAPOT", "I am a teapot", http.StatusTeapot, 9)

func ResponsesModule() graft.Module {
	return graft.NewModule("samples-responses",
		graft.Invoke(func(r *web.Router) {
			api := r.Group("/api/v1/samples")
			tags := []string{"samples"}

			web.Delete(api, "/nothing", web.Endpoint[web.Empty, web.Empty]{
				Name: "samples.nothing", Summary: "Returns 204 No Content", Tags: tags,
				Run: func(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil },
			})

			web.Post(api, "/accepted", web.Endpoint[web.Empty, map[string]string]{
				Name: "samples.accepted", Summary: "Custom success status (202)", Tags: tags, Status: http.StatusAccepted,
				Run: func(context.Context, web.Empty) (map[string]string, error) {
					return map[string]string{"state": "queued"}, nil
				},
			})

			web.Get(api, "/redirect", web.Endpoint[web.Empty, Redirect]{
				Name: "samples.redirect", Summary: "Responder: redirect", Tags: tags,
				// a Responder picks its own status, so the redirect is declared here
				Responses: []web.Response{web.Resp[web.Empty](302, "redirects to the params sample")},
				Run: func(context.Context, web.Empty) (Redirect, error) {
					return Redirect{To: "/api/v1/samples/params/1"}, nil
				},
			})

			web.Get(api, "/report.csv", web.Endpoint[web.Empty, CSVDownload]{
				Name: "samples.csv", Summary: "Responder: CSV download", Tags: tags,
				Run: func(context.Context, web.Empty) (CSVDownload, error) {
					return CSVDownload{Filename: "report.csv", Rows: [][]string{{"id", "name"}, {"1", "ada"}, {"2", "grace"}}}, nil
				},
			})

			web.Get(api, "/slow", web.Endpoint[SlowReq, map[string]string]{
				Name: "samples.slow", Summary: "Enforced 500ms timeout", Tags: tags, Timeout: 500 * time.Millisecond,
				Run: func(ctx context.Context, in SlowReq) (map[string]string, error) {
					select {
					case <-time.After(in.Delay.Value):
						return map[string]string{"done": in.Delay.Value.String()}, nil
					case <-ctx.Done():
						return nil, ctx.Err() // the framework maps this to 504 TIMEOUT
					}
				},
			})

			web.Get(api, "/old", web.Endpoint[web.Empty, map[string]string]{
				Name: "samples.old", Tags: tags, Since: "0.0.1",
				Deprecated: &web.Deprecation{Sunset: "2027-01-01", Replacement: "samples.params"},
				Run: func(context.Context, web.Empty) (map[string]string, error) {
					return map[string]string{"use": "samples.params"}, nil
				},
			})

			web.Get(api, "/teapot", web.Endpoint[web.Empty, web.Empty]{
				Name: "samples.teapot", Summary: "Any *errs.Error maps to a failure envelope", Tags: tags,
				Fails: []*errs.Error{errTeapot},
				Middleware: []web.Middleware{func(next http.Handler) http.Handler { // per-endpoint middleware
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("X-Sample-Wrapped", "yes")
						next.ServeHTTP(w, r)
					})
				}},
				Run: func(context.Context, web.Empty) (web.Empty, error) {
					return web.Empty{}, errTeapot.With("hint", "try coffee elsewhere")
				},
			})

			web.Get(r, "/plain", web.Endpoint[web.Empty, Text]{
				Name: "samples.plain", Summary: "Typed endpoint with a plain-text Responder", Tags: tags,
				Run: func(context.Context, web.Empty) (Text, error) { return "plain text\n", nil },
			})

			web.Get(r, "/panic", web.Endpoint[web.Empty, web.Empty]{
				Name: "samples.panic", Summary: "A panicking handler becomes a generic 500", Tags: tags,
				Fails: []*errs.Error{errs.Internal(nil)},
				Run:   func(context.Context, web.Empty) (web.Empty, error) { panic("sample panic") },
			})

			web.Get(r, "/missing", web.Endpoint[web.Empty, web.Empty]{
				Name: "samples.missing", Summary: "Returns a typed 404", Tags: tags,
				Fails: []*errs.Error{errs.NotFound("THING_NOT_FOUND", "no such thing")},
				Run: func(context.Context, web.Empty) (web.Empty, error) {
					return web.Empty{}, errs.NotFound("THING_NOT_FOUND", "no such thing")
				},
			})
		}),
	)
}
