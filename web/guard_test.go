package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
)

type recordingGuard struct {
	seen []Access
	deny error
}

type ctxKeyT struct{}

func (g *recordingGuard) Authorize(r *http.Request, a Access) (*http.Request, error) {
	g.seen = append(g.seen, a)
	if g.deny != nil {
		return r, g.deny
	}
	return r.WithContext(context.WithValue(r.Context(), ctxKeyT{}, "guarded")), nil
}

func guardedRouter() *Router {
	r := NewRouter()
	Get(r, "/open", Endpoint[Empty, Empty]{Name: "open", Public: true, Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	Get(r, "/secret", Endpoint[Empty, text]{Name: "secret", Auth: Scopes("a", "b"),
		Run: func(ctx context.Context, _ Empty) (text, error) { return text(ctx.Value(ctxKeyT{}).(string)), nil }})
	return r
}

func TestGuardReceivesDeclarationAndPropagatesContext(t *testing.T) {
	r, g := guardedRouter(), &recordingGuard{}
	r.SetGuard(g)
	w := do(r, "GET", "/secret", "")
	if w.Code != 200 || w.Body.String() != "guarded" {
		t.Fatalf("the guard's request (with identity in its context) must reach the handler: %d %q", w.Code, w.Body)
	}
	do(r, "GET", "/open", "")
	if len(g.seen) != 2 || g.seen[0].Endpoint != "secret" || strings.Join(g.seen[0].Auth.Scopes, ",") != "a,b" ||
		!g.seen[1].Public || g.seen[1].Auth != nil {
		t.Fatalf("%+v", g.seen)
	}
}

func TestGuardDenialNeverReachesHandler(t *testing.T) {
	r := guardedRouter()
	r.SetGuard(&recordingGuard{deny: errs.Forbidden("FORBIDDEN", "no")})
	w := do(r, "GET", "/secret", "")
	if p := problem(t, w); w.Code != 403 || p.Code != "FORBIDDEN" {
		t.Fatalf("%d %+v", w.Code, p)
	}
}

func TestDeclaredAuthFailsClosedWithoutAGuard(t *testing.T) {
	r := guardedRouter() // no guard installed
	w := do(r, "GET", "/secret", "")
	if p := problem(t, w); w.Code != 503 || p.Code != "AUTH_NOT_CONFIGURED" {
		t.Fatalf("a declared requirement must never be silently skipped: %d %+v", w.Code, p)
	}
	if w := do(r, "GET", "/open", ""); w.Code != 200 {
		t.Fatalf("endpoints without a declaration stay open: %d", w.Code)
	}
}

func TestServerRefusesToStartWithUnenforcedAuth(t *testing.T) {
	cfg := config.FromMap(map[string]any{"server": map[string]any{"port": 0}})
	app, err := graft.New(graft.WithLogger(quietLog), graft.WithConfig(cfg), Module(),
		graft.NewModule("t", graft.Invoke(func(r *Router) {
			Get(r, "/x", Endpoint[Empty, Empty]{Name: "x.secret", Auth: Authenticated(), Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
		})))
	if err != nil {
		t.Fatal(err)
	}
	err = app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "x.secret") || !strings.Contains(err.Error(), "no security module") {
		t.Fatalf("startup must fail loudly, naming the endpoint: %v", err)
	}
}
