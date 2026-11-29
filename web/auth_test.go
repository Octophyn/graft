package web

import (
	"reflect"
	"testing"
)

func TestAuthSpecBuildersDoNotShareState(t *testing.T) {
	base := Scopes("orders:read")
	a := base.AnyScopes("orders:write", "orders:admin").Via("jwt")
	b := base.AndRoles("admin")
	if len(base.ScopesAny) != 0 || len(base.Sources) != 0 || len(base.Roles) != 0 {
		t.Fatalf("a builder changed the value it was called on: %+v", base)
	}
	if len(a.Roles) != 0 || len(b.ScopesAny) != 0 {
		t.Fatalf("builders from one base leaked into each other: %+v %+v", a, b)
	}
}

func TestAuthSpecString(t *testing.T) {
	cases := []struct {
		spec *AuthSpec
		want string
	}{
		{Authenticated(), "authenticated"},
		{Scopes("a:r"), "a:r"},
		{Scopes("a:r", "a:w"), "a:r AND a:w"},
		{AnyScopes("a:r", "a:w"), "(a:r OR a:w)"},
		{Scopes("a:r").AnyScopes("a:w", "a:x"), "a:r AND (a:w OR a:x)"},
		{Roles("admin"), "role(admin)"},
		{AnyRoles("admin", "support").Via("jwt", "apikey"), "(role(admin) OR role(support)) via jwt|apikey"},
		{Via("jwt"), "authenticated via jwt"},
	}
	for _, c := range cases {
		if got := c.spec.String(); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func TestAuthSpecProblems(t *testing.T) {
	if got := Scopes("a:r").AnyScopes().AnyRoles().Via().Problems(); !reflect.DeepEqual(got,
		[]string{"AnyScopes() has no entries", "AnyRoles() has no entries", "Via() has no entries"}) {
		t.Fatalf("%v", got)
	}
	if got := AnyScopes("a:r").Problems(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

func TestGroupAuthSourcesAreInherited(t *testing.T) {
	d := scopeDefaults{auth: Via("jwt")}
	own := withDefaults(d, Endpoint[Empty, Empty]{Auth: Scopes("a:r")})
	if !reflect.DeepEqual(own.Auth.Sources, []string{"jwt"}) || !reflect.DeepEqual(own.Auth.Scopes, []string{"a:r"}) {
		t.Fatalf("own scopes with inherited sources: %+v", own.Auth)
	}
	named := withDefaults(d, Endpoint[Empty, Empty]{Auth: Scopes("a:r").Via("apikey")})
	if !reflect.DeepEqual(named.Auth.Sources, []string{"apikey"}) {
		t.Fatalf("an endpoint's own sources win: %+v", named.Auth)
	}
	open := withDefaults(d, Endpoint[Empty, Empty]{Public: true})
	if open.Auth != nil {
		t.Fatalf("a Public endpoint stays open: %+v", open.Auth)
	}
}
