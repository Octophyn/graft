package web

import (
	"slices"
	"strings"
)

// Roles declares that the caller must hold every listed role.
func Roles(r ...string) *AuthSpec { return (*AuthSpec)(nil).AndRoles(r...) }

// AnyScopes declares that the caller must hold at least one of the listed
// scopes (permissions).
func AnyScopes(s ...string) *AuthSpec { return (*AuthSpec)(nil).AnyScopes(s...) }

// AnyRoles declares that the caller must hold at least one of the listed roles.
func AnyRoles(r ...string) *AuthSpec { return (*AuthSpec)(nil).AnyRoles(r...) }

// Via declares that any authenticated caller may use the endpoint, provided
// one of the named sources (authenticators) authenticated it.
func Via(sources ...string) *AuthSpec { return (*AuthSpec)(nil).Via(sources...) }

// clone copies the spec so builder methods never change a shared value. A nil
// receiver gives an empty spec.
func (a *AuthSpec) clone() *AuthSpec {
	if a == nil {
		return &AuthSpec{}
	}
	c := *a
	c.Scopes, c.ScopesAny = slices.Clone(a.Scopes), slices.Clone(a.ScopesAny)
	c.Roles, c.RolesAny = slices.Clone(a.Roles), slices.Clone(a.RolesAny)
	c.Sources, c.empty = slices.Clone(a.Sources), slices.Clone(a.empty)
	return &c
}

// AndScopes returns a copy that also requires every listed scope.
func (a *AuthSpec) AndScopes(s ...string) *AuthSpec {
	c := a.clone()
	c.Scopes = append(c.Scopes, s...)
	return c
}

// AndRoles returns a copy that also requires every listed role.
func (a *AuthSpec) AndRoles(r ...string) *AuthSpec {
	c := a.clone()
	c.Roles = append(c.Roles, r...)
	return c
}

// AnyScopes returns a copy that also requires at least one of the listed
// scopes. Calling it with no scopes is an error reported at startup.
func (a *AuthSpec) AnyScopes(s ...string) *AuthSpec {
	c := a.clone()
	if len(s) == 0 {
		c.empty = append(c.empty, "AnyScopes()")
	}
	c.ScopesAny = append(c.ScopesAny, s...)
	return c
}

// AnyRoles returns a copy that also requires at least one of the listed roles.
// Calling it with no roles is an error reported at startup.
func (a *AuthSpec) AnyRoles(r ...string) *AuthSpec {
	c := a.clone()
	if len(r) == 0 {
		c.empty = append(c.empty, "AnyRoles()")
	}
	c.RolesAny = append(c.RolesAny, r...)
	return c
}

// Via returns a copy restricted to the named sources (authenticators): the
// caller must have been authenticated by any one of them, otherwise the answer
// is 403. Calling it with no names is an error reported at startup.
func (a *AuthSpec) Via(sources ...string) *AuthSpec {
	c := a.clone()
	if len(sources) == 0 {
		c.empty = append(c.empty, "Via()")
	}
	c.Sources = append(c.Sources, sources...)
	return c
}

// Problems lists mistakes in the declaration itself, such as an any-of list
// with no entries. The security module reports them at startup.
func (a *AuthSpec) Problems() []string {
	if a == nil {
		return nil
	}
	out := make([]string, 0, len(a.empty))
	for _, e := range a.empty {
		out = append(out, e+" has no entries")
	}
	return out
}

// String renders the requirement as an expression, for docs and logs:
// "orders:read AND (orders:write OR orders:admin) AND role(admin) via jwt|apikey".
func (a *AuthSpec) String() string {
	if a == nil {
		return ""
	}
	terms := slices.Clone(a.Scopes)
	if t := anyTerm(a.ScopesAny, ""); t != "" {
		terms = append(terms, t)
	}
	for _, r := range a.Roles {
		terms = append(terms, "role("+r+")")
	}
	if t := anyTerm(a.RolesAny, "role"); t != "" {
		terms = append(terms, t)
	}
	out := "authenticated"
	if len(terms) > 0 {
		out = strings.Join(terms, " AND ")
	}
	if len(a.Sources) > 0 {
		out += " via " + strings.Join(a.Sources, "|")
	}
	return out
}

func anyTerm(names []string, wrap string) string {
	if len(names) == 0 {
		return ""
	}
	parts := names
	if wrap != "" {
		parts = make([]string, len(names))
		for i, n := range names {
			parts[i] = wrap + "(" + n + ")"
		}
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}
