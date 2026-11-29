package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
)

var errScopeGone = errs.NotFound("SCOPE_GONE", "gone")
var errScopeBusy = errs.Conflict("SCOPE_BUSY", "busy")

func ping(context.Context, Empty) (text, error) { return "pong", nil }

func routeNamed(t *testing.T, r *Router, name string) Route {
	t.Helper()
	for _, rt := range r.Routes() {
		if rt.Name == name {
			return rt
		}
	}
	t.Fatalf("no route %q in %+v", name, r.Routes())
	return Route{}
}

func TestScopeDefaultsMergeIntoEndpoints(t *testing.T) {
	r := NewRouter()
	api := r.Scope("/api", GroupName("users"), GroupTags("users"), GroupFails(errScopeGone), GroupAuth(Scopes("u:read")))
	Get(api, "/a", Endpoint[Empty, text]{Name: "a", Tags: []string{"extra", "users"}, Fails: []*errs.Error{errScopeBusy}, Run: ping})
	Get(api, "/open", Endpoint[Empty, text]{Name: "open", Public: true, Run: ping})
	Get(api, "/own", Endpoint[Empty, text]{Name: "own", Auth: Authenticated(), Run: ping})

	a := routeNamed(t, r, "users.a")
	if a.Pattern != "/api/a" || !slices.Equal(a.Tags, []string{"users", "extra"}) ||
		!slices.Equal(a.Fails, []*errs.Error{errScopeGone, errScopeBusy}) ||
		a.Auth == nil || !slices.Equal(a.Auth.Scopes, []string{"u:read"}) {
		t.Fatalf("%+v", a)
	}
	if o := routeNamed(t, r, "users.open"); o.Auth != nil || !o.Public {
		t.Fatalf("public endpoint must stay open: %+v", o)
	}
	if o := routeNamed(t, r, "users.own"); o.Auth == nil || len(o.Auth.Scopes) != 0 {
		t.Fatalf("own auth must win: %+v", o)
	}
}

func TestScopeIsInheritedByGroupsButNotParent(t *testing.T) {
	r := NewRouter()
	api := r.Scope("/api", GroupTags("api"))
	sub := api.Group("/v1")
	Get(sub, "/x", Endpoint[Empty, text]{Name: "x", Run: ping})
	Get(r, "/y", Endpoint[Empty, text]{Name: "y", Run: ping})
	if x := routeNamed(t, r, "x"); !slices.Equal(x.Tags, []string{"api"}) || x.Pattern != "/api/v1/x" {
		t.Fatalf("%+v", x)
	}
	if y := routeNamed(t, r, "y"); len(y.Tags) != 0 {
		t.Fatalf("parent leaked: %+v", y)
	}
}

func TestScopeUseAppliesMiddleware(t *testing.T) {
	r := NewRouter()
	hit := false
	api := r.Scope("/api", GroupUse(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { hit = true; next.ServeHTTP(w, req) })
	}))
	Get(api, "/a", Endpoint[Empty, text]{Run: ping})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/a", nil))
	if !hit {
		t.Fatal("group middleware did not run")
	}
}

func TestHandleBuildsTheSameEndpoint(t *testing.T) {
	r := NewRouter()
	Get(r, "/h", Handle(ping, Name("h"), Summary("S"), Description("D"), Tags("t"), Fails(errScopeGone),
		Auth(Scopes("s")), Status(202), Since("1.0"), Idempotent(), StrictJSON(), Hidden()))
	h := routeNamed(t, r, "h")
	if h.Summary != "S" || h.Description != "D" || h.Status != 202 || h.Since != "1.0" || !h.Idempotent ||
		!h.Internal || h.Auth == nil || !slices.Equal(h.Tags, []string{"t"}) || len(h.Fails) != 1 {
		t.Fatalf("%+v", h)
	}
	Get(r, "/p", Handle(ping, Name("p"), Public(), Deprecated(Deprecation{Sunset: "2030-01-01"})))
	if p := routeNamed(t, r, "p"); !p.Public || p.Deprecated == nil || p.Deprecated.Sunset != "2030-01-01" {
		t.Fatalf("%+v", p)
	}
}

type scopeDep struct{ greeting text }

func TestRoutesInjectsDependenciesAndMountsUnderPrefix(t *testing.T) {
	cfg := config.FromMap(map[string]any{"server": map[string]any{"port": 0, "shutdown_delay": "0s"}})
	app, err := graft.New(graft.WithLogger(quietLog), graft.WithConfig(cfg), Module(),
		graft.NewModule("t",
			graft.Supply(&scopeDep{greeting: "hi"}),
			Routes("/api/v1", func(api *Router, d *scopeDep) {
				Get(api, "/hi", Handle(func(context.Context, Empty) (text, error) { return d.greeting, nil }, Name("hi")))
			}, GroupName("t"), GroupTags("t"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())
	var r *Router
	if err := app.Container().Invoke(func(rr *Router) { r = rr }); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/hi", nil))
	if w.Code != 200 || w.Body.String() != "hi" {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	if rt := routeNamed(t, r, "t.hi"); !slices.Equal(rt.Tags, []string{"t"}) {
		t.Fatalf("%+v", rt)
	}
}

func TestRoutesRejectsBadShapes(t *testing.T) {
	for name, fn := range map[string]any{
		"not a func": 42,
		"no router":  func(int) {},
		"no params":  func() {},
		"bad return": func(*Router) int { return 0 },
		"variadic":   func(*Router, ...int) {},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: want panic", name)
				}
			}()
			Routes("/x", fn)
		}()
	}
}
