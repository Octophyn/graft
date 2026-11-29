package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

var docMigrations = MigrationSet{Dir: "m", FS: fstest.MapFS{
	"m/001_docs.up.sql": {Data: []byte("CREATE TABLE docs (id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL, title TEXT NOT NULL);")},
}}

type Doc struct {
	ID       int64
	TenantID string
	Title    string
}

func as(tenant string) context.Context { return graft.WithTenant(context.Background(), tenant) }

func docRepo(t *testing.T) (*DB, *Repository[Doc, int64]) {
	t.Helper()
	d := newDB(t, docMigrations)
	r, err := NewRepository[Doc, int64](d, "docs", TenantColumn("tenant_id"))
	if err != nil {
		t.Fatal(err)
	}
	return d, r
}

func TestTenantColumnIsValidatedAtStartup(t *testing.T) {
	d := newDB(t, docMigrations)
	type noTenant struct {
		ID    int64
		Title string
	}
	if _, err := NewRepository[noTenant, int64](d, "docs", TenantColumn("tenant_id")); err == nil || !strings.Contains(err.Error(), "TenantID") {
		t.Fatalf("the error names the field that is missing: %v", err)
	}
	type numeric struct {
		ID       int64
		TenantID int
	}
	if _, err := NewRepository[numeric, int64](d, "docs", TenantColumn("tenant_id")); err == nil || !strings.Contains(err.Error(), "string field") {
		t.Fatalf("%v", err)
	}
	if _, err := NewRepository[Doc, int64](d, "docs", TenantColumn("id")); err == nil {
		t.Fatal("the ID column cannot be the tenant column")
	}
}

func TestTenantScopedRepositoryFailsClosed(t *testing.T) {
	_, r := docRepo(t)
	ctx := context.Background() // no tenant
	d := Doc{Title: "x"}
	checks := map[string]error{}
	_, checks["FindByID"] = r.FindByID(ctx, 1)
	_, checks["Exists"] = r.Exists(ctx, 1)
	_, checks["Find"] = r.Find(ctx, Page{})
	_, checks["Count"] = r.Count(ctx)
	checks["Insert"] = r.Insert(ctx, &d)
	checks["Update"] = r.Update(ctx, d)
	checks["Save"] = r.Save(ctx, &d)
	checks["Delete"] = r.Delete(ctx, 1)
	for op, err := range checks {
		if !errors.Is(err, ErrNoTenant) {
			t.Errorf("%s without a tenant must be refused, never run unscoped: %v", op, err)
		}
	}
	if e := errs.From(ErrNoTenant); e.Code != "TENANT_REQUIRED" || e.HTTPStatus != 400 {
		t.Fatalf("%+v", e)
	}
	if _, err := Tenant(ctx); !errors.Is(err, ErrNoTenant) {
		t.Fatal(err)
	}
	if tn, err := Tenant(as("acme")); err != nil || tn != "acme" {
		t.Fatalf("%q %v", tn, err)
	}
}

func TestTenantsCannotSeeOrTouchEachOthersRows(t *testing.T) {
	d, r := docRepo(t)
	acme, globex := as("acme"), as("globex")
	var a1, a2, g1 Doc
	a1, a2, g1 = Doc{Title: "a1"}, Doc{Title: "a2"}, Doc{Title: "g1"}
	for _, in := range []struct {
		ctx context.Context
		doc *Doc
	}{{acme, &a1}, {acme, &a2}, {globex, &g1}} {
		if err := r.Insert(in.ctx, in.doc); err != nil {
			t.Fatal(err)
		}
	}
	if a1.TenantID != "acme" || g1.TenantID != "globex" || a1.ID == 0 {
		t.Fatalf("Insert stamps the tenant of the request on the row: %+v %+v", a1, g1)
	}
	if rows, _ := r.Find(acme, Page{}); len(rows) != 2 || rows[0].Title != "a1" || rows[1].Title != "a2" {
		t.Fatalf("%+v", rows)
	}
	if rows, _ := r.Find(globex, Page{}); len(rows) != 1 || rows[0].Title != "g1" {
		t.Fatalf("%+v", rows)
	}
	if n, _ := r.Count(acme); n != 2 {
		t.Fatalf("count is per tenant: %d", n)
	}
	if page, _ := r.Find(acme, Page{Limit: 1, Offset: 1}); len(page) != 1 || page[0].Title != "a2" {
		t.Fatalf("paging works with the tenant condition: %+v", page)
	}

	// globex reaches for acme's row by its id, in every way
	if _, err := r.FindByID(globex, a1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a row of another tenant does not exist for you: %v", err)
	}
	if ok, _ := r.Exists(globex, a1.ID); ok {
		t.Fatal("Exists")
	}
	stolen := a1
	stolen.Title = "hijacked"
	stolen.TenantID = ""
	if err := r.Update(globex, stolen); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an update cannot reach another tenant's row: %v", err)
	}
	if err := r.Delete(globex, a1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if got, err := r.FindByID(acme, a1.ID); err != nil || got.Title != "a1" {
		t.Fatalf("acme's row is untouched: %+v %v", got, err)
	}

	// the owner can edit and delete
	a1.Title = "a1 edited"
	if err := r.Update(acme, a1); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.FindByID(acme, a1.ID); got.Title != "a1 edited" || got.TenantID != "acme" {
		t.Fatalf("%+v", got)
	}
	if err := r.Delete(acme, a2.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.Count(acme); n != 1 {
		t.Fatal(n)
	}
	var total int
	_ = d.QueryRow(context.Background(), "SELECT COUNT(*) FROM docs").Scan(&total)
	if total != 2 {
		t.Fatalf("the unscoped truth: acme 1 + globex 1 = 2, got %d", total)
	}
}

func TestRowsCannotBeMovedBetweenTenants(t *testing.T) {
	_, r := docRepo(t)
	acme := as("acme")
	doc := Doc{Title: "x"}
	_ = r.Insert(acme, &doc)

	forged := Doc{TenantID: "globex", Title: "smuggled"}
	if err := r.Insert(acme, &forged); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("a struct naming another tenant is refused, not silently rewritten: %v", err)
	}
	doc.TenantID = "globex"
	if err := r.Update(acme, doc); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("an update cannot move a row to another tenant: %v", err)
	}
	if got, _ := r.FindByID(acme, doc.ID); got.TenantID != "acme" {
		t.Fatalf("%+v", got)
	}
	// Save routes to Insert or Update and keeps the rules
	fresh := Doc{Title: "via save"}
	if err := r.Save(acme, &fresh); err != nil || fresh.TenantID != "acme" {
		t.Fatalf("%+v %v", fresh, err)
	}
	fresh.Title = "edited"
	if err := r.Save(acme, &fresh); err != nil {
		t.Fatal(err)
	}
	fresh.TenantID = "globex"
	if err := r.Save(acme, &fresh); !errors.Is(err, ErrTenantMismatch) {
		t.Fatal(err)
	}
}

func TestTenantScopingWorksInsideTransactions(t *testing.T) {
	d, r := docRepo(t)
	acme := as("acme")
	err := d.Tx(acme, func(ctx context.Context) error {
		for i := range 3 {
			if err := r.Insert(ctx, &Doc{Title: fmt.Sprint("t", i)}); err != nil {
				return err
			}
		}
		if n, _ := r.Count(ctx); n != 3 {
			return fmt.Errorf("inside the transaction: %d", n)
		}
		return errors.New("roll back")
	})
	if err == nil {
		t.Fatal("expected the rollback error")
	}
	if n, _ := r.Count(acme); n != 0 {
		t.Fatalf("rolled back: %d", n)
	}
}

// ---- database per tenant

var tdbSeq atomic.Int64

func tenantDBs(t *testing.T, opts ...TenantDBsOption) *TenantDBs {
	t.Helper()
	cfg := Config{Driver: "sqlite", DSN: fmt.Sprintf("file:tdb%d_{tenant}?mode=memory&cache=shared", tdbSeq.Add(1)),
		MaxOpenConns: 4, MaxIdleConns: 4, Migrate: "on", ConnMaxLifetime: 3600e9, ConnMaxIdleTime: 3600e9, PingTimeout: 1e9}
	td, err := NewTenantDBs(cfg, quiet, "test", docMigrations, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = td.Stop(context.Background()) })
	return td
}

func TestDatabasePerTenantIsolatesAndMigratesOnFirstUse(t *testing.T) {
	td := tenantDBs(t)
	if td.Open() != nil {
		t.Fatal("nothing is opened up front")
	}
	acme, err := td.For(as("acme"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acme.Exec(context.Background(), "INSERT INTO docs (tenant_id, title) VALUES ('acme', 'only in acme')"); err != nil {
		t.Fatalf("the schema was migrated when the database opened: %v", err)
	}
	globex, err := td.For(as("globex"))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	_ = globex.QueryRow(context.Background(), "SELECT COUNT(*) FROM docs").Scan(&n)
	if n != 0 {
		t.Fatalf("each tenant has its own database: globex sees %d of acme's rows", n)
	}
	if again, _ := td.For(as("acme")); again != acme {
		t.Fatal("a tenant's database is opened once and reused")
	}
	if got := td.Open(); len(got) != 2 || got[0] != "acme" || got[1] != "globex" {
		t.Fatalf("%v", got)
	}
	if _, err := td.For(context.Background()); !errors.Is(err, ErrNoTenant) {
		t.Fatalf("no tenant, no database: %v", err)
	}
	if err := td.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m := td.Metrics(); len(m) != 1 || m[0].Value != 2 {
		t.Fatalf("%+v", m)
	}
}

func TestTenantDatabaseIDsCannotInjectIntoTheDSN(t *testing.T) {
	td := tenantDBs(t)
	for _, bad := range []string{"../../etc/passwd", "a/b", "a b", "x?mode=rw", "ACME", "", "a.b", "a;b", strings.Repeat("a", 64), "%2e%2e"} {
		if _, err := td.ForTenant(context.Background(), bad); err == nil || errs.From(err).Code != "INVALID_TENANT" {
			t.Errorf("%q must be refused before it reaches a DSN: %v", bad, err)
		}
	}
	if len(td.Open()) != 0 {
		t.Fatal("nothing was opened")
	}
	if _, err := NewTenantDBs(Config{Driver: "sqlite", DSN: "file:fixed.db"}, quiet, "test", MigrationSet{}); err == nil || !strings.Contains(err.Error(), "{tenant}") {
		t.Fatalf("a DSN without the placeholder would give every tenant one database: %v", err)
	}
	if _, err := NewTenantDBs(Config{Driver: "nope", DSN: "x{tenant}"}, quiet, "test", MigrationSet{}); err == nil {
		t.Fatal("unknown driver")
	}
}

func TestTenantDatabaseLimitAndFailedOpens(t *testing.T) {
	td := tenantDBs(t, MaxTenants(2))
	for _, id := range []string{"a", "b"} {
		if _, err := td.ForTenant(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := td.ForTenant(context.Background(), "c"); !errors.Is(err, ErrTooManyTenants) {
		t.Fatalf("pools are bounded: %v", err)
	}
	if _, err := td.ForTenant(context.Background(), "a"); err != nil {
		t.Fatal("tenants already open still work at the limit")
	}

	// a database that cannot be opened is reported, and retried next time
	bad, _ := NewTenantDBs(Config{Driver: "sqlite", DSN: "file:/nonexistent-dir/{tenant}.db", MaxOpenConns: 2, MaxIdleConns: 1, Migrate: "on",
		ConnMaxLifetime: 3600e9, ConnMaxIdleTime: 3600e9, PingTimeout: 1e9}, quiet, "test", docMigrations)
	for range 2 {
		if _, err := bad.ForTenant(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), `tenant "x"`) {
			t.Fatalf("%v", err)
		}
	}
	if len(bad.Open()) != 0 {
		t.Fatal("a failed open leaves nothing behind")
	}
}

func TestConcurrentFirstUseOpensOnce(t *testing.T) {
	td := tenantDBs(t)
	var wg sync.WaitGroup
	got := make([]*DB, 16)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], _ = td.ForTenant(context.Background(), "burst")
		}()
	}
	wg.Wait()
	for _, d := range got {
		if d == nil || d != got[0] {
			t.Fatal("concurrent first uses must share one database")
		}
	}
}

func TestStoppingClosesEveryTenantDatabase(t *testing.T) {
	td := tenantDBs(t)
	d, _ := td.ForTenant(context.Background(), "acme")
	if err := td.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.Ping(); err == nil {
		t.Fatal("the pool must be closed")
	}
	if _, err := td.ForTenant(context.Background(), "acme"); err == nil {
		t.Fatal("no new databases after Stop")
	}
}
