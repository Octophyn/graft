package cache

import (
	"context"
	"fmt"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// ErrNoTenant is returned by a tenant-scoped cache when the context carries no
// tenant. It shares its code with the tenancy module's ErrTenantRequired.
var ErrNoTenant = errs.BadRequest("TENANT_REQUIRED", "this cache is per tenant: the context has no tenant")

// TenantKey is the key of a tenant-scoped cache: the tenant plus your key.
type TenantKey[K comparable] struct {
	Tenant string
	Key    K
}

// ForTenants scopes a cache by tenant: the key you pass is stored under the
// tenant in the context, so one tenant can never read, overwrite or delete
// another's entries, and a load for one tenant is never shared with another
// (the stampede protection is per tenant and key). A context with no tenant is an
// error, not a shared entry: a cache that falls back to "global" when the tenant
// is forgotten leaks data between tenants.
//
//	users := cache.NewTenantMemory[int, User](reg, "users", cache.TTL(time.Minute))
//	u, err := users.GetOrLoad(ctx, 7, load) // acme's user 7 and globex's are different entries
func ForTenants[K comparable, V any](inner Cache[TenantKey[K], V]) Cache[K, V] {
	return &tenantCache[K, V]{inner}
}

// NewTenantMemory is NewMemory for a per-tenant cache.
func NewTenantMemory[K comparable, V any](r *Registry, name string, opts ...Option) Cache[K, V] {
	return ForTenants(NewMemory[TenantKey[K], V](r, name, opts...))
}

// NewTenantRemote is NewRemote for a per-tenant cache. keyFn turns your key into
// text (default fmt.Sprint); in the shared store entries are named
// "<name>:<tenant>:<key>".
func NewTenantRemote[K comparable, V any](r *Registry, name string, store Store, codec Codec[V], keyFn func(K) string, opts ...Option) Cache[K, V] {
	if keyFn == nil {
		keyFn = func(k K) string { return fmt.Sprint(k) }
	}
	kf := KeyFunc(func(tk TenantKey[K]) string { return tk.Tenant + ":" + keyFn(tk.Key) })
	return ForTenants(NewRemote[TenantKey[K], V](r, name, store, codec, []RemoteOption[TenantKey[K]]{kf}, opts...))
}

type tenantCache[K comparable, V any] struct {
	inner Cache[TenantKey[K], V]
}

func (c *tenantCache[K, V]) key(ctx context.Context, k K) (TenantKey[K], error) {
	t := graft.TenantFrom(ctx)
	if t == "" {
		return TenantKey[K]{}, ErrNoTenant
	}
	if strings.ContainsAny(t, ": /") { // would make two tenants' keys collide in a shared store
		return TenantKey[K]{}, errs.BadRequest("INVALID_TENANT", "the tenant id is not valid")
	}
	return TenantKey[K]{t, k}, nil
}

func (c *tenantCache[K, V]) Get(ctx context.Context, key K) (V, bool, error) {
	tk, err := c.key(ctx, key)
	if err != nil {
		var zero V
		return zero, false, err
	}
	return c.inner.Get(ctx, tk)
}

func (c *tenantCache[K, V]) Set(ctx context.Context, key K, value V, opts ...CallOption) error {
	tk, err := c.key(ctx, key)
	if err != nil {
		return err
	}
	return c.inner.Set(ctx, tk, value, opts...)
}

func (c *tenantCache[K, V]) Delete(ctx context.Context, key K) error {
	tk, err := c.key(ctx, key)
	if err != nil {
		return err
	}
	return c.inner.Delete(ctx, tk)
}

func (c *tenantCache[K, V]) GetOrLoad(ctx context.Context, key K, load func(ctx context.Context) (V, error), opts ...CallOption) (V, error) {
	tk, err := c.key(ctx, key)
	if err != nil {
		var zero V
		return zero, err
	}
	return c.inner.GetOrLoad(ctx, tk, load, opts...)
}
