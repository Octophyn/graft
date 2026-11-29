package tenancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// logins stands in for the security module: Authorization: Bearer <name>.
var logins = map[string]graft.Identity{
	"alice": {Subject: "alice", Roles: []string{"user"}, Claims: map[string]any{"tenant": "acme"}},
	"bob":   {Subject: "bob", Roles: []string{"user"}, Claims: map[string]any{"tenant": "globex"}},
	"root":  {Subject: "root", Roles: []string{"support"}},
	"svc":   {Subject: "svc", Roles: []string{"service"}},
	"bad":   {Subject: "bad", Claims: map[string]any{"tenant": "A B/../x"}},
}

type fakeSecurity struct{}

func (fakeSecurity) Authorize(r *http.Request, a web.Access) (*http.Request, error) {
	name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, ok := logins[name]
	if ok {
		r = r.WithContext(graft.WithIdentity(r.Context(), id))
	}
	if a.Auth != nil && !ok {
		return r, errs.Unauthorized("UNAUTHENTICATED", "sign in")
	}
	return r, nil
}

type seen struct {
	Tenant string `json:"tenant"`
	User   string `json:"user"`
}

func mount(r *web.Router, name string, mode web.TenantMode, auth bool) {
	var spec *web.AuthSpec
	if auth {
		spec = web.Authenticated()
	}
	web.Get(r, "/"+name, web.Endpoint[web.Empty, seen]{Name: name, Tenant: mode, Auth: spec,
		Run: func(ctx context.Context, _ web.Empty) (seen, error) {
			id, _ := graft.IdentityFrom(ctx)
			return seen{graft.TenantFrom(ctx), id.Subject}, nil
		}})
}

// router builds a router with the endpoints, security-like authentication and
// the tenancy layer.
func router(t *testing.T, cfg Config, opts ...Option) *web.Router {
	t.Helper()
	if cfg.Header == "" {
		cfg.Header = "X-Tenant"
	}
	if cfg.Claim == "" {
		cfg.Claim = "tenant"
	}
	r := web.NewRouter()
	r.SetGuard(fakeSecurity{})
	r.WrapGuard(New(cfg, func(string) (any, bool) { return nil, false }, opts...).Wrap)
	mount(r, "required", web.TenantRequired, false)
	mount(r, "optional", web.TenantOptional, false)
	mount(r, "none", web.TenantNone, false)
	mount(r, "default", web.TenantDefault, false)
	mount(r, "secure", web.TenantRequired, true)
	return r
}

type reply struct {
	code   int
	seen   seen
	errors string
}

func call(r *web.Router, path string, hdr ...string) reply {
	req := httptest.NewRequest("GET", path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i] == "Host" {
			req.Host = hdr[i+1]
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := reply{code: rec.Code}
	var env web.Envelope[seen]
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if rec.Code == 200 {
		out.seen = env.Data
	} else {
		out.errors = env.Code
	}
	return out
}

func TestEndpointModes(t *testing.T) {
	r := router(t, Config{})
	if got := call(r, "/required"); got.code != 400 || got.errors != "TENANT_REQUIRED" {
		t.Fatalf("a required endpoint refuses a request with no tenant: %+v", got)
	}
	if got := call(r, "/required", "X-Tenant", "acme"); got.code != 200 || got.seen.Tenant != "acme" {
		t.Fatalf("the tenant reaches the handler's context: %+v", got)
	}
	if got := call(r, "/optional"); got.code != 200 || got.seen.Tenant != "" {
		t.Fatalf("%+v", got)
	}
	if got := call(r, "/optional", "X-Tenant", "acme"); got.seen.Tenant != "acme" {
		t.Fatalf("%+v", got)
	}
	if got := call(r, "/none", "X-Tenant", "acme"); got.code != 200 || got.seen.Tenant != "" {
		t.Fatalf("a tenant-less endpoint ignores the header, and does not even validate it: %+v", got)
	}
	if got := call(r, "/none", "X-Tenant", "../bad"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
	// "default" follows tenancy.require
	if got := call(r, "/default"); got.code != 200 {
		t.Fatalf("require is off by default: %+v", got)
	}
	strict := router(t, Config{Require: true})
	if got := call(strict, "/default"); got.code != 400 || got.errors != "TENANT_REQUIRED" {
		t.Fatalf("require: true makes undeclared endpoints need a tenant: %+v", got)
	}
	if got := call(strict, "/optional"); got.code != 200 {
		t.Fatalf("an explicit declaration beats the default: %+v", got)
	}
}

func TestTenantIDsAreValidatedAndNormalised(t *testing.T) {
	r := router(t, Config{})
	for _, bad := range []string{"../etc/passwd", "a b", "a.b", "-lead", strings.Repeat("a", 64), "acme;drop", "ünï", "a/b", "'", "%00"} {
		if got := call(r, "/required", "X-Tenant", bad); got.code != 400 || got.errors != "INVALID_TENANT" {
			t.Errorf("%q must be rejected: %+v", bad, got)
		}
	}
	for ok, want := range map[string]string{"acme": "acme", "ACME": "acme", " Acme ": "acme", "a": "a", "t-1_x": "t-1_x", strings.Repeat("a", 63): strings.Repeat("a", 63)} {
		if got := call(r, "/required", "X-Tenant", ok); got.code != 200 || got.seen.Tenant != want {
			t.Errorf("%q: %+v", ok, got)
		}
	}
	for _, s := range []string{"acme", "a1", "x_y-z"} {
		if !ValidID(s) {
			t.Errorf("ValidID(%q)", s)
		}
	}
	if ValidID("") || ValidID("Acme") || ValidID("a.b") {
		t.Error("ValidID is strict")
	}
}

func TestACallerBoundToATenantCannotActInAnother(t *testing.T) {
	r := router(t, Config{CrossTenantRoles: []string{"support"}})
	auth := func(who string, extra ...string) []string {
		return append([]string{"Authorization", "Bearer " + who}, extra...)
	}

	if got := call(r, "/secure", auth("alice")...); got.code != 200 || got.seen.Tenant != "acme" || got.seen.User != "alice" {
		t.Fatalf("the login names the tenant: no header needed: %+v", got)
	}
	if got := call(r, "/secure", auth("alice", "X-Tenant", "acme")...); got.code != 200 || got.seen.Tenant != "acme" {
		t.Fatalf("naming your own tenant is fine: %+v", got)
	}
	if got := call(r, "/secure", auth("alice", "X-Tenant", "globex")...); got.code != 403 || got.errors != "TENANT_MISMATCH" {
		t.Fatalf("THE isolation rule: alice's token cannot act in globex: %+v", got)
	}
	if got := call(r, "/secure", auth("bob", "X-Tenant", "acme")...); got.code != 403 || got.errors != "TENANT_MISMATCH" {
		t.Fatalf("%+v", got)
	}
	// case does not smuggle past the check
	if got := call(r, "/secure", auth("alice", "X-Tenant", "GLOBEX")...); got.code != 403 {
		t.Fatalf("%+v", got)
	}
	// a malformed claim is distrusted, not interpreted
	if got := call(r, "/secure", auth("bad")...); got.code != 400 || got.errors != "INVALID_TENANT" {
		t.Fatalf("%+v", got)
	}
	// even endpoints that merely accept a tenant apply the rule
	if got := call(r, "/optional", auth("alice", "X-Tenant", "globex")...); got.code != 403 {
		t.Fatalf("%+v", got)
	}
	if got := call(r, "/optional", auth("alice")...); got.seen.Tenant != "acme" {
		t.Fatalf("a bound login brings its tenant even to an optional endpoint: %+v", got)
	}
	// support staff may name any tenant, but must name one
	if got := call(r, "/secure", auth("root", "X-Tenant", "globex")...); got.code != 200 || got.seen.Tenant != "globex" {
		t.Fatalf("%+v", got)
	}
	if got := call(r, "/secure", auth("root")...); got.code != 400 || got.errors != "TENANT_REQUIRED" {
		t.Fatalf("%+v", got)
	}
	// a bound login is still bound when it has a cross-tenant role and names another: allowed
	logins["both"] = graft.Identity{Subject: "both", Roles: []string{"support"}, Claims: map[string]any{"tenant": "acme"}}
	defer delete(logins, "both")
	if got := call(r, "/secure", auth("both", "X-Tenant", "globex")...); got.code != 200 || got.seen.Tenant != "globex" {
		t.Fatalf("%+v", got)
	}
}

func TestLoginsWithNoTenantNeedMembership(t *testing.T) {
	// default: a login that is not bound to any tenant cannot pick one
	r := router(t, Config{})
	if got := call(r, "/secure", "Authorization", "Bearer svc", "X-Tenant", "acme"); got.code != 403 || got.errors != "TENANT_NOT_PERMITTED" {
		t.Fatalf("logged in is not the same as a member: %+v", got)
	}
	// but it does not need to name one for an optional endpoint
	if got := call(r, "/optional", "Authorization", "Bearer svc"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
	// anonymous callers may name a tenant: it is only a namespace for public endpoints
	if got := call(r, "/required", "X-Tenant", "acme"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
	// allow_unbound opts in
	open := router(t, Config{AllowUnbound: true})
	if got := call(open, "/secure", "Authorization", "Bearer svc", "X-Tenant", "acme"); got.code != 200 || got.seen.Tenant != "acme" {
		t.Fatalf("%+v", got)
	}
	// a membership check decides case by case
	member := router(t, Config{}, WithMembership(func(_ context.Context, id graft.Identity, tenant string) error {
		if id.Subject == "svc" && tenant == "acme" {
			return nil
		}
		return errs.Forbidden("NOT_A_MEMBER", "not a member")
	}))
	if got := call(member, "/secure", "Authorization", "Bearer svc", "X-Tenant", "acme"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
	if got := call(member, "/secure", "Authorization", "Bearer svc", "X-Tenant", "globex"); got.code != 403 || got.errors != "NOT_A_MEMBER" {
		t.Fatalf("%+v", got)
	}
}

func TestStrictModeChecksTheDirectory(t *testing.T) {
	cfg := map[string]any{"acme": map[string]any{"active": true, "name": "Acme Inc"}, "gone": map[string]any{"active": false}}
	lookup := func(key string) (any, bool) {
		parts := strings.Split(key, ".") // tenants.<id>.<field>
		if len(parts) == 3 && parts[0] == "tenants" {
			if t, ok := cfg[parts[1]].(map[string]any); ok {
				v, ok := t[parts[2]]
				return v, ok
			}
		}
		return nil, false
	}
	r := web.NewRouter()
	r.WrapGuard(New(Config{Header: "X-Tenant", Claim: "tenant", Strict: true}, lookup).Wrap)
	mount(r, "required", web.TenantRequired, false)
	if got := call(r, "/required", "X-Tenant", "acme"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
	if got := call(r, "/required", "X-Tenant", "nowhere"); got.code != 404 || got.errors != "TENANT_NOT_FOUND" {
		t.Fatalf("an unknown tenant: %+v", got)
	}
	if got := call(r, "/required", "X-Tenant", "gone"); got.code != 403 || got.errors != "TENANT_SUSPENDED" {
		t.Fatalf("a suspended tenant: %+v", got)
	}

	// a custom directory replaces configuration
	custom := web.NewRouter()
	custom.WrapGuard(New(Config{Header: "X-Tenant", Claim: "tenant", Strict: true}, lookup, WithDirectory(dirFunc(func(_ context.Context, id string) (Info, error) {
		if id == "dbtenant" {
			return Info{ID: id, Active: true}, nil
		}
		return Info{}, ErrUnknownTenant
	}))).Wrap)
	mount(custom, "required", web.TenantRequired, false)
	if got := call(custom, "/required", "X-Tenant", "dbtenant"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
	if got := call(custom, "/required", "X-Tenant", "acme"); got.code != 404 {
		t.Fatalf("the custom directory is the authority: %+v", got)
	}
	// without strict, nothing is checked
	loose := router(t, Config{})
	if got := call(loose, "/required", "X-Tenant", "anyone"); got.code != 200 {
		t.Fatalf("%+v", got)
	}
}

type dirFunc func(context.Context, string) (Info, error)

func (f dirFunc) Lookup(ctx context.Context, id string) (Info, error) { return f(ctx, id) }

func TestSubdomainAndResolverOrder(t *testing.T) {
	r := router(t, Config{Subdomain: "example.com"})
	for host, want := range map[string]string{"acme.example.com": "acme", "acme.example.com:8443": "acme", "ACME.Example.COM": "acme"} {
		if got := call(r, "/required", "Host", host); got.code != 200 || got.seen.Tenant != want {
			t.Errorf("%s: %+v", host, got)
		}
	}
	for _, host := range []string{"example.com", "a.b.example.com", "acme.example.org", "notexample.com", "localhost"} {
		if got := call(r, "/required", "Host", host); got.code != 400 || got.errors != "TENANT_REQUIRED" {
			t.Errorf("%s names no tenant: %+v", host, got)
		}
	}
	if got := call(r, "/required", "Host", "acme.example.com", "X-Tenant", "globex"); got.seen.Tenant != "globex" {
		t.Fatalf("the header is tried first: %+v", got)
	}
	// a custom resolver replaces both
	byPath := router(t, Config{}, WithResolver(ResolverFunc(func(r *http.Request) (string, bool) { v := r.URL.Query().Get("org"); return v, v != "" })))
	if got := call(byPath, "/required?org=zeta"); got.seen.Tenant != "zeta" {
		t.Fatalf("%+v", got)
	}
	if got := call(byPath, "/required", "X-Tenant", "acme"); got.code != 400 {
		t.Fatalf("the default header is no longer consulted: %+v", got)
	}
}

func TestTheLayerFailsClosedWithoutAnAuthenticator(t *testing.T) {
	r := web.NewRouter()
	r.WrapGuard(New(Config{Header: "X-Tenant", Claim: "tenant"}, func(string) (any, bool) { return nil, false }).Wrap)
	mount(r, "secure", web.TenantOptional, true)
	mount(r, "open", web.TenantOptional, false)
	if got := call(r, "/secure"); got.code != 503 || got.errors != "AUTH_NOT_CONFIGURED" {
		t.Fatalf("a tenancy layer must never stand in for authentication: %+v", got)
	}
	if got := call(r, "/open", "X-Tenant", "acme"); got.code != 200 || got.seen.Tenant != "acme" {
		t.Fatalf("%+v", got)
	}
}

func TestModuleWiresTheLayerWhateverTheOrder(t *testing.T) {
	for _, securityFirst := range []bool{true, false} {
		var rt *web.Router
		sec := graft.NewModule("sec", graft.Invoke(func(r *web.Router) { r.SetGuard(fakeSecurity{}) }))
		probe := graft.NewModule("probe", graft.Invoke(func(r *web.Router) {
			rt = r
			mount(r, "required", web.TenantRequired, false)
			mount(r, "secure", web.TenantRequired, true)
		}))
		cfg := graft.WithConfig(config.FromMap(map[string]any{"tenancy": map[string]any{"cross_tenant_roles": []string{"support"}}}))
		opts := []graft.Option{graft.WithLogger(quiet), cfg, web.Module()}
		if securityFirst {
			opts = append(opts, sec, Module(), probe)
		} else {
			opts = append(opts, Module(), sec, probe)
		}
		if _, err := graft.New(opts...); err != nil {
			t.Fatal(err)
		}
		if got := call(rt, "/secure", "Authorization", "Bearer alice", "X-Tenant", "globex"); got.code != 403 || got.errors != "TENANT_MISMATCH" {
			t.Fatalf("securityFirst=%v: the isolation rule holds whatever the module order: %+v", securityFirst, got)
		}
		if got := call(rt, "/secure", "Authorization", "Bearer alice"); got.code != 200 || got.seen.Tenant != "acme" {
			t.Fatalf("securityFirst=%v: %+v", securityFirst, got)
		}
		if got := call(rt, "/secure"); got.code != 401 {
			t.Fatalf("authentication still happens first: %+v", got)
		}
	}
}

func TestRequire(t *testing.T) {
	if _, err := Require(context.Background()); !errors.Is(err, ErrTenantRequired) {
		t.Fatalf("%v", err)
	}
	if tn, err := Require(graft.WithTenant(context.Background(), "acme")); err != nil || tn != "acme" {
		t.Fatalf("%q %v", tn, err)
	}
}

type paySettings struct {
	Currency string `default:"USD"`
	Limit    int    `default:"10" validate:"min=1,max=1000"`
}

func TestSettingsPerTenant(t *testing.T) {
	cfg := config.FromMap(map[string]any{
		"payments": map[string]any{"currency": "EUR"},
		"tenants": map[string]any{
			"acme": map[string]any{"payments": map[string]any{"limit": 500}},
			"bad":  map[string]any{"payments": map[string]any{"limit": 5000}},
		},
	})
	s, err := NewSettings[paySettings](cfg, "payments")
	if err != nil {
		t.Fatal(err)
	}
	ctx := func(id string) context.Context { return graft.WithTenant(context.Background(), id) }
	if v, err := s.For(context.Background()); err != nil || v != (paySettings{"EUR", 10}) {
		t.Fatalf("no tenant: the common settings: %+v %v", v, err)
	}
	if v, err := s.For(ctx("acme")); err != nil || v != (paySettings{"EUR", 500}) {
		t.Fatalf("acme overrides one key: %+v %v", v, err)
	}
	if v, err := s.For(ctx("globex")); err != nil || v != (paySettings{"EUR", 10}) {
		t.Fatalf("a tenant with no overrides: %+v %v", v, err)
	}
	if _, err := s.For(ctx("bad")); err == nil || !strings.Contains(err.Error(), `tenant "bad"`) || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("a tenant's invalid override is an error naming the tenant and key: %v", err)
	}
	if _, err := s.ForTenant("../x"); !errors.Is(err, ErrInvalidTenant) {
		t.Fatalf("ids are validated before they become config keys: %v", err)
	}
	if a, _ := s.ForTenant("acme"); a.Limit != 500 {
		t.Fatal("cached results stay right")
	}
	if _, err := NewSettings[paySettings](config.FromMap(map[string]any{"payments": map[string]any{"limit": 0}}), "payments"); err == nil {
		t.Fatal("a mistake in the common settings fails at startup")
	}
}

func TestSettingsCacheIsBounded(t *testing.T) {
	cfg := config.FromMap(map[string]any{"pay": map[string]any{"x": 1}})
	s, err := NewSettings[struct{ X int }](cfg, "pay")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3*maxCachedTenants; i++ {
		if _, err := s.ForTenant(fmt.Sprintf("t%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(s.cache); n > maxCachedTenants {
		t.Fatalf("cache holds %d entries", n)
	}
}
