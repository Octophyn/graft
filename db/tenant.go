package db

import (
	"context"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// The tenant errors share their codes with the tenancy module's, so
// errors.Is(err, tenancy.ErrTenantRequired) is true for ErrNoTenant too.
var (
	// ErrNoTenant is returned by a tenant-scoped operation when the context
	// carries no tenant.
	ErrNoTenant = errs.BadRequest("TENANT_REQUIRED", "this operation needs a tenant: none was given")
	// ErrTenantMismatch is returned when a row names a tenant other than the one
	// in the context.
	ErrTenantMismatch = errs.Forbidden("TENANT_MISMATCH", "the row belongs to a different tenant")
)

// Tenant returns the tenant in ctx, or ErrNoTenant. Use it in hand-written SQL
// on tenant-scoped tables, where the Repository's automatic scoping does not
// reach:
//
//	tenant, err := db.Tenant(ctx)
//	rows, err := db.QueryAll[Doc](ctx, d, "SELECT ... FROM docs WHERE tenant_id = ? AND ...", tenant, ...)
func Tenant(ctx context.Context) (string, error) {
	if t := graft.TenantFrom(ctx); t != "" {
		return t, nil
	}
	return "", ErrNoTenant
}
