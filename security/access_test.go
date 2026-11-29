package security

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/web"
)

const apiKey = "0123456789abcdef-api-key"

func ok(context.Context, web.Empty) (web.Empty, error) { return web.Empty{}, nil }

func routePublic(r *web.Router, path string) {
	web.Get(r, path, web.Endpoint[web.Empty, web.Empty]{Name: strings.TrimPrefix(path, "/"), Public: true, Run: ok})
}

func route(r *web.Router, path string, a *web.AuthSpec) {
	web.Get(r, path, web.Endpoint[web.Empty, web.Empty]{Name: strings.TrimPrefix(path, "/"), Auth: a, Run: ok})
}

// startAccess boots an app with the given routes. It returns Start's error so
// tests can assert on startup validation.
func startAccess(t *testing.T, routes func(*web.Router), opts ...ModuleOption) (*harness, error) {
	t.Helper()
	logs := &capture{}
	cfg := map[string]any{
		"server":   map[string]any{"port": 0},
		"security": map[string]any{"jwt": map[string]any{"secret": secret32}},
	}
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(logs, nil))), graft.WithConfig(config.FromMap(cfg)),
		web.Module(), Module(opts...), graft.NewModule("api", graft.Invoke(routes)))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	var srv *web.Server
	_ = app.Container().Invoke(func(s *web.Server) { srv = s })
	return &harness{base: "http://" + srv.Addr(), logs: logs, app: app}, nil
}

func testCatalog() *StaticCatalog {
	return NewCatalog().Roles("admin", "support").
		Permissions("orders:read", "orders:write", "orders:admin", "reports:read")
}

func apiKeySource() ModuleOption {
	return WithSource("apikey", APIKeys("X-API-Key", map[string]graft.Identity{
		apiKey: {Subject: "svc", Scopes: []string{"reports:read", "orders:read"}, Roles: []string{"service"}},
	}), nil)
}

func TestAndOrConditionsAndSources(t *testing.T) {
	h, err := startAccess(t, func(r *web.Router) {
		route(r, "/and", web.Scopes("orders:read", "orders:write"))
		route(r, "/or", web.AnyScopes("orders:write", "orders:admin"))
		route(r, "/mixed", web.Scopes("orders:read").AnyScopes("orders:write", "orders:admin"))
		route(r, "/roles-all", web.Roles("admin", "support"))
		route(r, "/roles-any", web.AnyRoles("admin", "support"))
		route(r, "/jwt-only", web.Scopes("orders:read").Via("jwt"))
		route(r, "/key-only", web.Via("apikey"))
		route(r, "/either", web.Scopes("orders:read").Via("jwt", "apikey"))
	}, WithCatalog(testCatalog()), apiKeySource())
	if err != nil {
		t.Fatal(err)
	}
	jwt := func(roles, scopes []string) string { return token(t, "ada", roles, scopes) }
	cases := []struct {
		name, path string
		hdr        []string
		want       int
	}{
		{"and: both", "/and", []string{"Authorization", jwt(nil, []string{"orders:read", "orders:write"})}, 200},
		{"and: one missing", "/and", []string{"Authorization", jwt(nil, []string{"orders:read"})}, 403},
		{"or: first", "/or", []string{"Authorization", jwt(nil, []string{"orders:write"})}, 200},
		{"or: second", "/or", []string{"Authorization", jwt(nil, []string{"orders:admin"})}, 200},
		{"or: neither", "/or", []string{"Authorization", jwt(nil, []string{"orders:read"})}, 403},
		{"mixed: read+admin", "/mixed", []string{"Authorization", jwt(nil, []string{"orders:read", "orders:admin"})}, 200},
		{"mixed: only the or-part", "/mixed", []string{"Authorization", jwt(nil, []string{"orders:admin"})}, 403},
		{"mixed: only the and-part", "/mixed", []string{"Authorization", jwt(nil, []string{"orders:read"})}, 403},
		{"roles all: both", "/roles-all", []string{"Authorization", jwt([]string{"admin", "support"}, nil)}, 200},
		{"roles all: one", "/roles-all", []string{"Authorization", jwt([]string{"admin"}, nil)}, 403},
		{"roles any: one", "/roles-any", []string{"Authorization", jwt([]string{"support"}, nil)}, 200},
		{"roles any: none", "/roles-any", []string{"Authorization", jwt([]string{"other"}, nil)}, 403},
		// with a catalog a scope and a role never stand in for each other
		{"a role does not satisfy a scope", "/and", []string{"Authorization", jwt([]string{"orders:read", "orders:write"}, nil)}, 403},
		{"a scope does not satisfy a role", "/roles-any", []string{"Authorization", jwt(nil, []string{"admin"})}, 403},
		{"no credentials", "/and", nil, 401},
		{"bad credentials", "/and", []string{"Authorization", "Bearer nope"}, 401},

		{"jwt on a jwt-only route", "/jwt-only", []string{"Authorization", jwt(nil, []string{"orders:read"})}, 200},
		{"api key on a jwt-only route", "/jwt-only", []string{"X-API-Key", apiKey}, 403},
		{"jwt on an apikey-only route", "/key-only", []string{"Authorization", jwt(nil, nil)}, 403},
		{"api key on an apikey-only route", "/key-only", []string{"X-API-Key", apiKey}, 200},
		{"either: jwt", "/either", []string{"Authorization", jwt(nil, []string{"orders:read"})}, 200},
		{"either: api key", "/either", []string{"X-API-Key", apiKey}, 200},
		{"allowed source, missing scope", "/either", []string{"Authorization", jwt(nil, nil)}, 403},
		{"source restriction without credentials is a 401", "/jwt-only", nil, 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code, body, _ := h.do(t, "GET", c.path, c.hdr...); code != c.want {
				t.Fatalf("%s: got %d, want %d (%s)", c.path, code, c.want, body)
			}
		})
	}
	if !strings.Contains(h.logs.String(), "source_not_allowed") {
		t.Fatal("a refused source must be audit-logged")
	}
}

func TestDefaultSources(t *testing.T) {
	h, err := startAccess(t, func(r *web.Router) {
		route(r, "/plain", web.Authenticated())
		route(r, "/key", web.Via("apikey"))
	}, WithCatalog(testCatalog()), apiKeySource(), WithDefaultSources("jwt"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := h.do(t, "GET", "/plain", "X-API-Key", apiKey); code != 403 {
		t.Fatalf("the default sources exclude apikey: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/plain", "Authorization", token(t, "ada", nil, nil)); code != 200 {
		t.Fatalf("jwt is a default source: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/key", "X-API-Key", apiKey); code != 200 {
		t.Fatalf("an endpoint's own Via overrides the default: %d", code)
	}
}

func TestGroupSourcesAreInherited(t *testing.T) {
	h, err := startAccess(t, func(r *web.Router) {
		api := r.Scope("/g", web.GroupAuth(web.Via("jwt")))
		route(api, "/inherits", web.Scopes("orders:read"))
		route(api, "/overrides", web.Scopes("orders:read").Via("apikey"))
	}, WithCatalog(testCatalog()), apiKeySource())
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := h.do(t, "GET", "/g/inherits", "X-API-Key", apiKey); code != 403 {
		t.Fatalf("an endpoint with its own Auth inherits the group's sources: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/g/overrides", "X-API-Key", apiKey); code != 200 {
		t.Fatalf("its own Via wins: %d", code)
	}
}

func TestStartupRejectsInvalidDeclarations(t *testing.T) {
	cases := map[string]struct {
		routes func(*web.Router)
		want   []string
	}{
		"unknown permission with a suggestion": {func(r *web.Router) { route(r, "/a", web.Scopes("order:read")) },
			[]string{`unknown permission "order:read"`, `did you mean "orders:read"`, "a:"}},
		"scope without the resource:action form": {func(r *web.Router) { route(r, "/a", web.Scopes("admin")) },
			[]string{`scope "admin" must have the form resource:action`}},
		"unknown permission in an any-list": {func(r *web.Router) { route(r, "/a", web.AnyScopes("orders:read", "orders:delete")) },
			[]string{`unknown permission "orders:delete"`}},
		"unknown role": {func(r *web.Router) { route(r, "/a", web.Roles("admn")) },
			[]string{`unknown role "admn"`, `did you mean "admin"`}},
		"unknown role in an any-list": {func(r *web.Router) { route(r, "/a", web.AnyRoles("admin", "root")) },
			[]string{`unknown role "root"`}},
		"unknown source": {func(r *web.Router) { route(r, "/a", web.Via("jwtt")) },
			[]string{`unknown source "jwtt"`, `did you mean "jwt"`}},
		"empty any-list": {func(r *web.Router) { route(r, "/a", web.Scopes("orders:read").AnyScopes()) },
			[]string{"AnyScopes() has no entries"}},
		"empty via": {func(r *web.Router) { route(r, "/a", web.Scopes("orders:read").Via()) },
			[]string{"Via() has no entries"}},
		"every problem is listed at once": {func(r *web.Router) {
			route(r, "/a", web.Scopes("nope:read"))
			route(r, "/b", web.Roles("nobody"))
		}, []string{`unknown permission "nope:read"`, `unknown role "nobody"`}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := startAccess(t, c.routes, WithCatalog(testCatalog()))
			if err == nil {
				t.Fatal("startup must fail")
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

func TestStartupRejectsABadCatalogAndDefaultSource(t *testing.T) {
	routes := func(r *web.Router) { route(r, "/a", web.Authenticated()) }
	if _, err := startAccess(t, routes, WithCatalog(NewCatalog().Permissions("orders-read").Roles("a:b"))); err == nil ||
		!strings.Contains(err.Error(), "resource:action") || !strings.Contains(err.Error(), "valid role name") {
		t.Fatalf("a malformed catalog must stop startup: %v", err)
	}
	if _, err := startAccess(t, routes, WithDefaultSources("ghost")); err == nil || !strings.Contains(err.Error(), `unknown default source "ghost"`) {
		t.Fatalf("a default source that does not exist must stop startup: %v", err)
	}
	failing := CatalogFunc(func(context.Context) (CatalogData, error) { return CatalogData{}, errors.New("db down") })
	if _, err := startAccess(t, routes, WithCatalog(failing)); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("a catalog that cannot load must stop startup: %v", err)
	}
}

func TestWithoutACatalogTheOldRulesHold(t *testing.T) {
	h, err := startAccess(t, func(r *web.Router) {
		route(r, "/admin", web.Scopes("admin"))
		route(r, "/typo", web.Scopes("orders:wrte")) // unvalidated, as before
	})
	if err != nil {
		t.Fatalf("no catalog, no validation: %v", err)
	}
	if code, _, _ := h.do(t, "GET", "/admin", "Authorization", token(t, "ada", []string{"admin"}, nil)); code != 200 {
		t.Fatalf("a role still satisfies a same-named scope without a catalog: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/typo", "Authorization", token(t, "ada", nil, nil)); code != 403 {
		t.Fatalf("got %d", code)
	}
}

func TestGrantResolverReplacesTokenGrantsAndIsCached(t *testing.T) {
	var calls atomic.Int32
	resolver := GrantsFunc(func(_ context.Context, id graft.Identity) (Grants, error) {
		calls.Add(1)
		if id.Subject == "ada" {
			return Grants{Roles: []string{"admin"}, Scopes: []string{"orders:write"}}, nil
		}
		return Grants{}, nil
	})
	var sec *Security
	h, err := startAccess(t, func(r *web.Router) { route(r, "/w", web.Scopes("orders:write").AndRoles("admin")) },
		WithCatalog(testCatalog()), WithJWTGrants(resolver))
	if err != nil {
		t.Fatal(err)
	}
	_ = h.app.Container().Invoke(func(s *Security) { sec = s })

	// the token claims nothing; the resolver grants everything
	ada := token(t, "ada", nil, nil)
	for i := 0; i < 3; i++ {
		if code, _, _ := h.do(t, "GET", "/w", "Authorization", ada); code != 200 {
			t.Fatalf("grants must come from the resolver: %d", code)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("grants are cached per subject: %d lookups", calls.Load())
	}
	// and a token that claims everything gets nothing the resolver did not grant
	if code, _, _ := h.do(t, "GET", "/w", "Authorization", token(t, "bob", []string{"admin"}, []string{"orders:write"})); code != 403 {
		t.Fatalf("token claims must not count when a resolver owns the grants: %d", code)
	}
	sec.InvalidateGrants("jwt", "ada")
	h.do(t, "GET", "/w", "Authorization", ada)
	if calls.Load() != 3 { // bob's lookup + ada again
		t.Fatalf("an invalidated subject is looked up again: %d", calls.Load())
	}
}

func TestResolverFailureIs503AndNotCached(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	resolver := GrantsFunc(func(context.Context, graft.Identity) (Grants, error) {
		if fail.Load() {
			return Grants{}, errors.New("db down")
		}
		return Grants{Scopes: []string{"orders:read"}}, nil
	})
	h, err := startAccess(t, func(r *web.Router) {
		route(r, "/r", web.Scopes("orders:read"))
		routePublic(r, "/open")
	}, WithCatalog(testCatalog()), WithJWTGrants(resolver))
	if err != nil {
		t.Fatal(err)
	}
	tok := token(t, "ada", nil, nil)
	if code, body, _ := h.do(t, "GET", "/r", "Authorization", tok); code != 503 || !strings.Contains(body, "PERMISSIONS_UNAVAILABLE") {
		t.Fatalf("a resolver failure is a 503, not a 403: %d %s", code, body)
	}
	if code, _, _ := h.do(t, "GET", "/open", "Authorization", tok); code != 200 {
		t.Fatalf("an open endpoint still answers when grants are unavailable: %d", code)
	}
	fail.Store(false)
	if code, _, _ := h.do(t, "GET", "/r", "Authorization", tok); code != 200 {
		t.Fatalf("errors must not be cached: %d", code)
	}
}

func TestPerSourceGrantsAndIdentitySource(t *testing.T) {
	keyGrants := GrantsFunc(func(_ context.Context, id graft.Identity) (Grants, error) {
		return Grants{Scopes: []string{"reports:read"}}, nil // the key only identifies; the database decides
	})
	h, err := startAccess(t, func(r *web.Router) {
		web.Get(r, "/who", web.Endpoint[web.Empty, map[string]string]{Name: "who", Auth: web.Scopes("reports:read"),
			Run: func(ctx context.Context, _ web.Empty) (map[string]string, error) {
				id, _ := graft.IdentityFrom(ctx)
				return map[string]string{"source": id.Source}, nil
			}})
	}, WithCatalog(testCatalog()),
		WithSource("apikey", APIKeys("X-API-Key", map[string]graft.Identity{apiKey: {Subject: "svc"}}), keyGrants))
	if err != nil {
		t.Fatal(err)
	}
	if code, body, _ := h.do(t, "GET", "/who", "X-API-Key", apiKey); code != 200 || !strings.Contains(body, `"source":"apikey"`) {
		t.Fatalf("the handler sees which source authenticated: %d %s", code, body)
	}
	if code, body, _ := h.do(t, "GET", "/who", "Authorization", token(t, "ada", nil, []string{"reports:read"})); code != 200 || !strings.Contains(body, `"source":"jwt"`) {
		t.Fatalf("jwt keeps its token grants: %d %s", code, body)
	}
}

func TestSourceNamesMustBeValidAndUnique(t *testing.T) {
	k := APIKeys("X-API-Key", nil)
	log := slog.New(slog.NewTextHandler(&capture{}, nil))
	if _, err := New(Config{}, log, web.NewRouter(), WithSource("k", k, nil), WithSource("k", k, nil)); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("a duplicate source name must be rejected: %v", err)
	}
	if _, err := New(Config{}, log, web.NewRouter(), WithSource("bad name", k, nil)); err == nil {
		t.Fatal("an invalid source name must be rejected")
	}
}

func TestGrantsFromClaims(t *testing.T) {
	g, _ := GrantsFromClaims("realm_access.roles", "scope").Grants(context.Background(), graft.Identity{Claims: map[string]any{
		"realm_access": map[string]any{"roles": []any{"admin"}}, "scope": "orders:read orders:write",
	}})
	if len(g.Roles) != 1 || g.Roles[0] != "admin" || len(g.Scopes) != 2 {
		t.Fatalf("%+v", g)
	}
}

// A resolver that narrows what the database grants by what the token was
// issued for. Two tokens of one subject must not share a cache entry, or the
// down-scoped token borrows the broad one's grants.
func TestCachedGrantsAreKeyedByCredentialNotJustSubject(t *testing.T) {
	var calls atomic.Int32
	resolver := GrantsFunc(func(_ context.Context, id graft.Identity) (Grants, error) {
		calls.Add(1)
		return Grants{Scopes: slices.DeleteFunc(slices.Clone(id.Scopes), func(s string) bool { return !strings.HasPrefix(s, "orders:") })}, nil
	})
	var sec *Security
	h, err := startAccess(t, func(r *web.Router) { route(r, "/w", web.Scopes("orders:write")) },
		WithCatalog(testCatalog()), WithJWTGrants(resolver))
	if err != nil {
		t.Fatal(err)
	}
	_ = h.app.Container().Invoke(func(s *Security) { sec = s })
	broad := token(t, "ada", nil, []string{"orders:write", "orders:read"})
	narrow := token(t, "ada", nil, []string{"orders:read"})
	if code, _, _ := h.do(t, "GET", "/w", "Authorization", broad); code != 200 {
		t.Fatalf("broad token: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/w", "Authorization", narrow); code != 403 {
		t.Fatalf("a narrow token of the same subject must not reuse the broad token's cached grants: %d", code)
	}
	h.do(t, "GET", "/w", "Authorization", broad)
	if calls.Load() != 2 {
		t.Fatalf("each credential is looked up once and then cached: %d lookups", calls.Load())
	}
	sec.InvalidateGrants("jwt", "ada")
	h.do(t, "GET", "/w", "Authorization", broad)
	h.do(t, "GET", "/w", "Authorization", narrow)
	if calls.Load() != 4 {
		t.Fatalf("InvalidateGrants drops every credential of the subject: %d lookups", calls.Load())
	}
}

func TestGrantsFromClaimsIsNotCached(t *testing.T) {
	h, err := startAccess(t, func(r *web.Router) { route(r, "/w", web.Scopes("orders:write")) },
		WithCatalog(testCatalog()), WithJWTGrants(GrantsFromClaims("roles", "scope")))
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := h.do(t, "GET", "/w", "Authorization", token(t, "ada", nil, []string{"orders:write"})); code != 200 {
		t.Fatalf("broad: %d", code)
	}
	if code, _, _ := h.do(t, "GET", "/w", "Authorization", token(t, "ada", nil, []string{"orders:read"})); code != 403 {
		t.Fatalf("narrow: %d", code)
	}
}

// An authenticator that cannot check credentials (its store is down) answers
// 503, not 401: the client should retry, not throw away a good login.
func TestUnavailableAuthenticatorIs503(t *testing.T) {
	down := AuthenticatorFunc(func(r *http.Request) (graft.Identity, bool, error) {
		if r.Header.Get("X-Key") == "" {
			return graft.Identity{}, false, nil
		}
		return graft.Identity{}, false, Unavailable(errors.New("key database unreachable"))
	})
	h, err := startAccess(t, func(r *web.Router) { route(r, "/r", web.Scopes("orders:read")) },
		WithCatalog(testCatalog()), WithSource("apikey", down, nil))
	if err != nil {
		t.Fatal(err)
	}
	code, body, hdr := h.do(t, "GET", "/r", "X-Key", "k1")
	if code != 503 || !strings.Contains(body, "AUTHENTICATION_UNAVAILABLE") || strings.Contains(body, "unreachable") {
		t.Fatalf("got %d %s", code, body)
	}
	if hdr.Get("Www-Authenticate") != "" {
		t.Fatal("a 503 is not a challenge")
	}
	if code, _, _ := h.do(t, "GET", "/r"); code != 401 {
		t.Fatalf("no credentials is still a 401: %d", code)
	}
}
