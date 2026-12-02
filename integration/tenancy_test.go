package integration

// Multi-tenancy on the real databases: a database per tenant (db.TenantDBs)
// and a shared table scoped by a tenant column (db.TenantColumn).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/errs"
)

type tenantNote struct {
	ID       int64
	TenantID string
	Title    string
}

// tenantDSN turns the engine's DSN into a template whose database is
// prefix + {tenant}.
func tenantDSN(e engine, dsn, prefix string) string {
	if e.name == "postgres" {
		return strings.Replace(dsn, "/graft?", "/"+prefix+"{tenant}?", 1)
	}
	return strings.Replace(dsn, ")/graft?", ")/"+prefix+"{tenant}?", 1)
}

// TestDatabasePerTenant opens each tenant's own database on first use,
// migrates it, keeps tenants apart, shares one open among concurrent first
// uses, bounds how many are open, and retries a tenant whose open failed.
func TestDatabasePerTenant(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		admin := e.open(t, dsn, db.MigrationSet{})
		ctx := context.Background()
		prefix := fmt.Sprintf("it_t%d_", seq.Add(1))
		create := func(tenant string) {
			t.Helper()
			if _, err := admin.Exec(ctx, "CREATE DATABASE "+prefix+tenant); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if e.name == "postgres" {
					_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+prefix+tenant+" WITH (FORCE)")
				} else {
					_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+prefix+tenant)
				}
			})
		}
		create("acme")
		create("globex")
		cfg := e.cfg(tenantDSN(e, dsn, prefix))
		cfg.Migrate, cfg.MaxOpenConns, cfg.MaxIdleConns = "on", 4, 4
		mig := migFS(map[string]string{"001_notes.up.sql": "CREATE TABLE notes (id " + e.serial + ", tenant_id VARCHAR(64) NOT NULL, title VARCHAR(200) NOT NULL);"})
		tdb, err := db.NewTenantDBs(cfg, quiet, "test", mig, db.MaxTenants(2))
		if err != nil {
			t.Fatal(err)
		}
		defer tdb.Stop(context.Background())

		// 16 concurrent first uses of one tenant share a single open.
		var wg sync.WaitGroup
		got := make([]*db.DB, 16)
		errsSeen := make([]error, 16)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], errsSeen[i] = tdb.For(graft.WithTenant(ctx, "acme"))
			}()
		}
		wg.Wait()
		for i := range got {
			if errsSeen[i] != nil || got[i] != got[0] {
				t.Fatalf("concurrent first uses must share one database: %v, %p vs %p", errsSeen[i], got[i], got[0])
			}
		}
		acme := got[0]
		globex, err := tdb.ForTenant(ctx, "globex")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acme.Exec(ctx, "INSERT INTO notes (tenant_id, title) VALUES ('acme', 'secret plan')"); err != nil {
			t.Fatalf("each tenant database is migrated when opened: %v", err)
		}
		var n int
		if err := globex.QueryRow(ctx, "SELECT COUNT(*) FROM notes").Scan(&n); err != nil || n != 0 {
			t.Fatalf("globex sees %d of acme's rows (%v)", n, err)
		}

		if _, err := tdb.ForTenant(ctx, "initech"); !errors.Is(err, db.ErrTooManyTenants) {
			t.Fatalf("a third tenant goes past MaxTenants(2): %v", err)
		}
		var e2 *errs.Error
		if _, err := tdb.ForTenant(ctx, "../etc"); !errors.As(err, &e2) || e2.Code != "INVALID_TENANT" {
			t.Fatalf("an invalid tenant id never reaches a DSN: %v", err)
		}
		if _, err := tdb.For(ctx); !errors.Is(err, db.ErrNoTenant) {
			t.Fatalf("no tenant in the context: %v", err)
		}

		// A tenant whose database does not exist yet fails, and is opened by
		// the next caller once it has been provisioned.
		more, err := db.NewTenantDBs(cfg, quiet, "test", mig, db.MaxTenants(5))
		if err != nil {
			t.Fatal(err)
		}
		defer more.Stop(context.Background())
		if _, err := more.ForTenant(ctx, "hooli"); err == nil {
			t.Fatal("a tenant without a database must fail")
		}
		create("hooli")
		if _, err := more.ForTenant(ctx, "hooli"); err != nil {
			t.Fatalf("the failed open is retried once the database exists: %v", err)
		}
	})
}

// TestTenantColumnOnRealDatabases checks the shared-table model: every
// repository operation is scoped to the context's tenant.
func TestTenantColumnOnRealDatabases(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d := e.open(t, dsn, db.MigrationSet{})
		tbl := e.table(t, d, "CREATE TABLE {t} (id "+e.serial+", tenant_id VARCHAR(64) NOT NULL, title VARCHAR(200) NOT NULL)")
		r, err := db.NewRepository[tenantNote, int64](d, tbl, db.TenantColumn("tenant_id"))
		if err != nil {
			t.Fatal(err)
		}
		acme, globex := graft.WithTenant(context.Background(), "acme"), graft.WithTenant(context.Background(), "globex")
		a := tenantNote{Title: "acme's"}
		if err := r.Insert(acme, &a); err != nil || a.ID == 0 || a.TenantID != "acme" {
			t.Fatalf("insert stamps the tenant: %+v %v", a, err)
		}
		g := tenantNote{Title: "globex's"}
		if err := r.Insert(globex, &g); err != nil {
			t.Fatal(err)
		}
		if _, err := r.FindByID(globex, a.ID); !db.IsNotFound(err) {
			t.Fatalf("another tenant's row is not found: %v", err)
		}
		if err := r.Update(globex, tenantNote{ID: a.ID, Title: "hijacked"}); !db.IsNotFound(err) {
			t.Fatalf("another tenant's row cannot be updated: %v", err)
		}
		if err := r.Update(globex, tenantNote{ID: a.ID, TenantID: "acme", Title: "hijacked"}); !errors.Is(err, db.ErrTenantMismatch) {
			t.Fatalf("a row cannot be edited as another tenant: %v", err)
		}
		if err := r.Delete(globex, a.ID); !db.IsNotFound(err) {
			t.Fatalf("another tenant's row cannot be deleted: %v", err)
		}
		if n, err := r.Count(acme); err != nil || n != 1 {
			t.Fatalf("acme counts %d (%v)", n, err)
		}
		if _, err := r.Count(context.Background()); !errors.Is(err, db.ErrNoTenant) {
			t.Fatalf("no tenant is an error, never all tenants: %v", err)
		}
		// Saving a row unchanged is not "not found", whatever the server
		// reports as affected rows.
		if err := r.Update(acme, a); err != nil {
			t.Fatalf("updating a row with the values it already has: %v", err)
		}
		got, err := r.FindByID(acme, a.ID)
		if err != nil || got.Title != "acme's" {
			t.Fatalf("%+v %v", got, err)
		}
	})
}
