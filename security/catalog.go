package security

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

var (
	permissionRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*:[a-z][a-z0-9_.-]*$`)
	roleRE       = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
	sourceRE     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)
)

// ValidPermission reports whether s has the permission form "resource:action",
// for example "orders:read" or "users:write".
func ValidPermission(s string) bool { return permissionRE.MatchString(s) }

// ValidRole reports whether s is a valid role name: letters, digits, '_', '-'
// and '.', starting with a letter, and no ':' (that is the permission form).
func ValidRole(s string) bool { return roleRE.MatchString(s) }

// CatalogData is the set of role and permission names an application defines.
type CatalogData struct {
	// Roles are the valid role names ("admin").
	Roles []string
	// Permissions are the valid scopes, in "resource:action" form ("orders:read").
	Permissions []string
}

// Catalog supplies the roles and permissions an application defines. When one
// is registered (WithCatalog), startup fails if an endpoint declares a role or
// scope that is not in it, so a typo cannot silently lock everyone out.
type Catalog interface {
	// Load returns the defined roles and permissions. It is called once, at
	// startup, after every route is registered; an error stops startup.
	Load(ctx context.Context) (CatalogData, error)
}

// CatalogFunc adapts a function to a Catalog, for names kept in a database or
// fetched from a provider.
type CatalogFunc func(ctx context.Context) (CatalogData, error)

// Load implements Catalog.
func (f CatalogFunc) Load(ctx context.Context) (CatalogData, error) { return f(ctx) }

// StaticCatalog is a Catalog defined in code.
type StaticCatalog struct {
	mu   sync.Mutex
	data CatalogData
}

// NewCatalog starts an empty in-code catalog:
//
//	security.NewCatalog().
//	    Roles("admin", "support").
//	    Permissions("orders:read", "orders:write")
func NewCatalog() *StaticCatalog { return &StaticCatalog{} }

// Roles adds role names.
func (c *StaticCatalog) Roles(names ...string) *StaticCatalog {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data.Roles = append(c.data.Roles, names...)
	return c
}

// Permissions adds permission names ("resource:action").
func (c *StaticCatalog) Permissions(names ...string) *StaticCatalog {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data.Permissions = append(c.data.Permissions, names...)
	return c
}

// Load implements Catalog.
func (c *StaticCatalog) Load(context.Context) (CatalogData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CatalogData{Roles: slices.Clone(c.data.Roles), Permissions: slices.Clone(c.data.Permissions)}, nil
}

// check reports the malformed names in the catalog itself.
func (d CatalogData) check() []string {
	var out []string
	for _, r := range d.Roles {
		if !ValidRole(r) {
			out = append(out, fmt.Sprintf("catalog role %q is not a valid role name", r))
		}
	}
	for _, p := range d.Permissions {
		if !ValidPermission(p) {
			out = append(out, fmt.Sprintf("catalog permission %q must have the form resource:action (for example orders:read)", p))
		}
	}
	return out
}

// suggest returns the candidate closest to name, or "" when none is close.
func suggest(name string, candidates []string) string {
	best, bestD := "", len(name)/3+2
	for _, c := range candidates {
		if d := editDistance(name, c); d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// unknown formats "unknown <kind> "x" (did you mean "y"?)".
func unknown(kind, name string, known []string) string {
	msg := fmt.Sprintf("unknown %s %q", kind, name)
	if s := suggest(name, known); s != "" {
		msg += fmt.Sprintf(" (did you mean %q?)", s)
	}
	return msg
}

// validate checks every declared access against the catalog and the registered
// sources, and returns one error listing every problem.
func (s *Security) validate(ctx context.Context) error {
	var problems []string
	var cat CatalogData
	if s.catalog != nil {
		var err error
		if cat, err = s.catalog.Load(ctx); err != nil {
			return fmt.Errorf("security: load catalog: %w", err)
		}
		problems = append(problems, cat.check()...)
	}
	sources := s.guard.sourceNames()
	for _, d := range s.guard.defaultSources {
		if !slices.Contains(sources, d) {
			problems = append(problems, unknown("default source", d, sources))
		}
	}
	for _, r := range s.router.Routes() {
		if r.Auth == nil {
			continue
		}
		label := r.Name
		if label == "" {
			label = strings.TrimSpace(r.Method + " " + r.Pattern)
		}
		add := func(msg string) { problems = append(problems, label+": "+msg) }
		for _, p := range r.Auth.Problems() {
			add(p)
		}
		if s.catalog != nil {
			for _, p := range slices.Concat(r.Auth.Scopes, r.Auth.ScopesAny) {
				switch {
				case !ValidPermission(p):
					add(fmt.Sprintf("scope %q must have the form resource:action (for example orders:read)", p))
				case !slices.Contains(cat.Permissions, p):
					add(unknown("permission", p, cat.Permissions))
				}
			}
			for _, role := range slices.Concat(r.Auth.Roles, r.Auth.RolesAny) {
				if !slices.Contains(cat.Roles, role) {
					add(unknown("role", role, cat.Roles))
				}
			}
		}
		for _, src := range r.Auth.Sources {
			if !slices.Contains(sources, src) {
				add(unknown("source", src, sources))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("security: invalid access declarations:\n  - %s", strings.Join(slices.Compact(problems), "\n  - "))
}
