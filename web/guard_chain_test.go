package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft/errs"
)

type mark struct{ name string }

func recorder(name string, trace *[]string) func(Guard) Guard {
	return func(inner Guard) Guard {
		return guardFunc(func(r *http.Request, a Access) (*http.Request, error) {
			*trace = append(*trace, name+">")
			if inner != nil {
				var err error
				if r, err = inner.Authorize(r, a); err != nil {
					return r, err
				}
			}
			*trace = append(*trace, "<"+name)
			return r, nil
		})
	}
}

func pingRouter() *Router {
	r := NewRouter()
	Get(r, "/ping", Endpoint[Empty, map[string]string]{Name: "ping", Auth: Authenticated(),
		Run: func(context.Context, Empty) (map[string]string, error) { return map[string]string{"ok": "yes"}, nil }})
	return r
}

func TestGuardLayersStackInOrderWhateverTheModuleOrder(t *testing.T) {
	for _, baseFirst := range []bool{true, false} {
		var trace []string
		r := NewRouter()
		base := guardFunc(func(req *http.Request, a Access) (*http.Request, error) {
			trace = append(trace, "base")
			return req, nil
		})
		if baseFirst {
			r.SetGuard(base)
		}
		r.WrapGuard(recorder("outer", &trace))
		if !baseFirst {
			r.SetGuard(base) // a module installed after the wrapper must not displace it
		}
		if _, err := r.Guard().Authorize(httptest.NewRequest("GET", "/", nil), Access{}); err != nil {
			t.Fatal(err)
		}
		if strings.Join(trace, " ") != "outer> base <outer" {
			t.Fatalf("baseFirst=%v: the layer wraps the guard: %v", baseFirst, trace)
		}
		if !r.Authenticates() {
			t.Fatal("a base guard is installed")
		}
	}
}

func TestLayersAloneDoNotCountAsAuthentication(t *testing.T) {
	var trace []string
	r := pingRouter()
	r.WrapGuard(recorder("layer", &trace))
	if r.Authenticates() {
		t.Fatal("a wrapper with nothing inside cannot authenticate anyone")
	}
	if open := r.unguarded(); len(open) != 1 || open[0] != "ping" {
		t.Fatalf("an endpoint declaring Auth must still fail startup with only wrapping layers: %v", open)
	}
	if r.Guard() == nil {
		t.Fatal("the layers still apply")
	}
	r.SetGuard(guardFunc(func(req *http.Request, a Access) (*http.Request, error) { return req, nil }))
	if len(r.unguarded()) != 0 {
		t.Fatal("with a real guard the endpoint is protected")
	}
}

func TestTenantDeclarationReachesTheDescriptorAndAccess(t *testing.T) {
	r := NewRouter()
	var seen []TenantMode
	r.SetGuard(guardFunc(func(req *http.Request, a Access) (*http.Request, error) {
		seen = append(seen, a.Tenant)
		return req, nil
	}))
	for name, mode := range map[string]TenantMode{"def": TenantDefault, "req": TenantRequired, "opt": TenantOptional, "none": TenantNone} {
		Get(r, "/"+name, Endpoint[Empty, Empty]{Name: name, Tenant: mode, Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	}
	for _, p := range []string{"/req", "/opt", "/none", "/def"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", p, rec.Code)
		}
	}
	if len(seen) != 4 || seen[0] != TenantRequired || seen[1] != TenantOptional || seen[2] != TenantNone || seen[3] != TenantDefault {
		t.Fatalf("the guard sees each endpoint's declaration: %v", seen)
	}
	d := r.Describe(AppDoc{Name: "t"}, DefaultConfig())
	got := map[string]string{}
	for _, e := range d.Endpoints {
		got[e.Name] = e.Tenant
	}
	if got["req"] != "required" || got["opt"] != "optional" || got["none"] != "none" || got["def"] != "" {
		t.Fatalf("%v", got)
	}
	_ = errs.New
}

func TestTenantErrorsAreDocumentedOnTenantEndpointsOnly(t *testing.T) {
	r := NewRouter()
	for name, mode := range map[string]TenantMode{"req": TenantRequired, "opt": TenantOptional, "none": TenantNone, "def": TenantDefault} {
		Get(r, "/"+name, Endpoint[Empty, Empty]{Name: name, Tenant: mode, Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	}
	d := r.Describe(AppDoc{Name: "t"}, DefaultConfig())
	has := func(name, code string) bool {
		for _, e := range d.Endpoints {
			if e.Name == name {
				for _, c := range e.Errors {
					if c == code {
						return true
					}
				}
			}
		}
		return false
	}
	if !has("req", "TENANT_REQUIRED") || !has("req", "TENANT_MISMATCH") || !has("req", "TENANT_SUSPENDED") {
		t.Fatal("a required endpoint can answer with every tenant error")
	}
	if has("opt", "TENANT_REQUIRED") || !has("opt", "INVALID_TENANT") || !has("opt", "TENANT_MISMATCH") {
		t.Fatal("an optional one cannot be missing its tenant, but can have a wrong one")
	}
	if has("none", "TENANT_MISMATCH") || has("def", "TENANT_REQUIRED") {
		t.Fatal("endpoints that do not declare a tenant do not claim tenant errors")
	}
	for _, e := range d.Errors {
		if strings.HasPrefix(e.Code, "TENANT_") && e.Standard {
			t.Fatalf("%s must not be a global standard error: %+v", e.Code, e)
		}
	}
}
