package tenancy

import (
	"context"
	"fmt"
	"sync"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// Settings gives per-tenant configuration of a struct section: the common values
// from the section, overridden by anything the tenant sets under
// tenants.<id>.<section>. The section's defaults and validation apply to the
// result, so a tenant's bad override fails (naming the key) rather than being
// used.
//
// Settings follow configuration reloads (see config.Dynamic), for every tenant
// at once: the common section is a Dynamic, so an invalid edit to it rejects
// the reload, and the per-tenant results are dropped after each reload and
// bound again on next use.
//
//	payments:               # common
//	  currency: EUR
//	  limit: 100
//	tenants:
//	  acme:
//	    payments:
//	      limit: 500        # acme: EUR, 500
//
//	settings, _ := tenancy.NewSettings[PaymentsConfig](cfg, "payments")
//	pc, err := settings.For(ctx)
type Settings[T any] struct {
	cfg     *config.Config
	section string
	common  *config.Dynamic[T]

	mu    sync.Mutex
	cache map[string]T
}

// maxCachedTenants bounds the per-tenant cache. In non-strict mode any valid id
// may be asked for; past the bound the cache is emptied and refilled by use.
const maxCachedTenants = 1024

// NewSettings binds the common section now, so a mistake in it fails startup.
func NewSettings[T any](cfg *config.Config, section string) (*Settings[T], error) {
	common, err := config.NewDynamic[T](cfg, section)
	if err != nil {
		return nil, err
	}
	s := &Settings[T]{cfg: cfg, section: section, common: common, cache: map[string]T{}}
	cfg.OnReload(func() { // every tenant switches to the reloaded files together
		s.mu.Lock()
		clear(s.cache)
		s.mu.Unlock()
	})
	return s, nil
}

// For returns the settings of the tenant in ctx (the common ones when there is
// none).
func (s *Settings[T]) For(ctx context.Context) (T, error) {
	return s.ForTenant(graft.TenantFrom(ctx))
}

// ForTenant returns the settings of a tenant ("" is the common settings).
func (s *Settings[T]) ForTenant(id string) (T, error) {
	if id == "" {
		return s.common.Get(), nil
	}
	if !ValidID(id) {
		var zero T
		return zero, ErrInvalidTenant
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.cache[id]; ok {
		return v, nil
	}
	v, err := config.Bind[T](s.cfg.Overlay("tenants."+id+"."+s.section, s.section), s.section)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("tenancy: settings of tenant %q: %w", id, err)
	}
	if len(s.cache) >= maxCachedTenants { // bounded: a flood of distinct ids must not grow memory
		clear(s.cache)
	}
	s.cache[id] = v
	return v, nil
}
