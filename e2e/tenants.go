package e2e

// Multi-tenancy (graft/tenancy).
//
// One service, many customers, kept apart. Four layers, each of which fails
// closed:
//
//   - Who is the tenant? tenancy.Module() resolves it from the login's own
//     "tenant" claim, the X-Tenant header or the subdomain. A caller bound to one
//     tenant (carol: acme, dave: globex) cannot act in another (403
//     TENANT_MISMATCH); a login with no tenant cannot just pick one; support
//     staff (role "support", or admin) may. Tenants can be required to exist and
//     be active (tenancy.strict, tenants.<id>.active).
//   - Which endpoints are tenant-scoped? Each declares it: web.TenantRequired.
//     The same applies to gRPC methods.
//   - Where is the data? Two isolation models, shown side by side:
//       shared schema   db.TenantColumn: one table, every row carries tenant_id,
//                       and the Repository adds the tenant to every query. With
//                       no tenant in the context it refuses to run at all.
//       database each   db.TenantDBs: a database per tenant, opened and
//                       migrated on first use.
//     cache.NewTenantMemory does the same for caches: acme's user 7 and globex's
//     are different entries, and a load is never shared across tenants.
//   - Per-tenant configuration: tenancy.Settings gives the common branding
//     settings with whatever tenants.<id>.branding overrides.
//
// Logs, jobs, messages and the outbox already carry the tenant.

import (
	"context"
	"embed"
	"log/slog"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/tenancy"
	"github.com/Octophyn/graft/web"
)

//go:embed ledgermigrations/*.sql
var ledgerMigrationFiles embed.FS

// ---- shared schema: notes with a tenant column

type TenantNote struct {
	ID       int64  `json:"id"`
	TenantID string `json:"tenant_id"`
	Title    string `json:"title"`
}

type TenantNoteBody struct {
	Title string `json:"title"`
}

func (b *TenantNoteBody) Fields() []web.Decl {
	return []web.Decl{web.Field(&b.Title).Required().MinLen(1).MaxLen(100)}
}

type CreateTenantNoteReq struct{ Body web.Body[TenantNoteBody] }
type TenantNoteReq struct{ ID web.Path[int64] }

func (r *TenantNoteReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

func NewTenantNotes(d *db.DB) (*db.Repository[TenantNote, int64], error) {
	return db.NewRepository[TenantNote, int64](d, "tenant_notes", db.TenantColumn("tenant_id"))
}

// ---- database per tenant: a ledger

type LedgerEntry struct {
	ID     int64  `json:"id"`
	Memo   string `json:"memo"`
	Amount int    `json:"amount"`
}

type LedgerBody struct {
	Memo   string `json:"memo"`
	Amount int    `json:"amount"`
}

func (b *LedgerBody) Fields() []web.Decl {
	return []web.Decl{web.Field(&b.Memo).Required().MaxLen(100), web.Field(&b.Amount).Required()}
}

type AddLedgerReq struct{ Body web.Body[LedgerBody] }

// NewLedgerDBs reads the "tenant_database" section: a DSN with {tenant} in it.
func NewLedgerDBs(c *config.Config, log *slog.Logger, info graft.Info) (*db.TenantDBs, error) {
	cfg, err := config.Bind[db.Config](c, "tenant_database")
	if err != nil {
		return nil, err
	}
	return db.NewTenantDBs(cfg, log.With("component", "ledger"), info.Profile, db.MigrationSet{FS: ledgerMigrationFiles, Dir: "ledgermigrations"})
}

// ---- per-tenant settings and a per-tenant cache

// BrandingConfig is the common "branding" section; tenants override keys under
// tenants.<id>.branding.
type BrandingConfig struct {
	Name  string `default:"Graft"`
	Color string `default:"#2a6df4"`
	Limit int    `default:"10" validate:"min=1,max=1000"`
}

type Branding struct {
	Tenant      string `json:"tenant"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Limit       int    `json:"limit"`
	BannerLoads int    `json:"banner_loads"` // how many times this process built a banner (a per-tenant cache saves the rest)
}

type bannerCache struct {
	c     cache.Cache[string, string]
	loads *int
}

func TenantSampleModule() graft.Module {
	return graft.NewModule("samples-tenants",
		graft.Provide(NewTenantNotes, NewLedgerDBs),
		graft.Provide(func(c *config.Config) (*tenancy.Settings[BrandingConfig], error) {
			return tenancy.NewSettings[BrandingConfig](c, "branding")
		}),
		graft.Provide(func(reg *cache.Registry) *bannerCache {
			return &bannerCache{c: cache.NewTenantMemory[string, string](reg, "tenant-banners"), loads: new(int)}
		}),
		graft.Invoke(func(r *web.Router, notes *db.Repository[TenantNote, int64], ledgers *db.TenantDBs,
			settings *tenancy.Settings[BrandingConfig], banners *bannerCache) {
			api := r.Group("/api/v1/samples/tenants")
			tags := []string{"samples", "tenancy"}

			web.Post(api, "/notes", web.Endpoint[CreateTenantNoteReq, TenantNote]{
				Name: "samples.tenant_notes.create", Summary: "Create a note in the caller's tenant (shared schema)", Tags: tags,
				Tenant: web.TenantRequired, Status: 201,
				Run: func(ctx context.Context, in CreateTenantNoteReq) (TenantNote, error) {
					n := TenantNote{Title: in.Body.Value.Title}
					return n, notes.Insert(ctx, &n) // the repository stamps the tenant
				},
			})
			web.Get(api, "/notes", web.Endpoint[web.Empty, []TenantNote]{
				Name: "samples.tenant_notes.list", Summary: "The tenant's notes, and only those", Tags: tags, Tenant: web.TenantRequired,
				Run: func(ctx context.Context, _ web.Empty) ([]TenantNote, error) {
					rows, err := notes.Find(ctx, db.Page{})
					if rows == nil {
						rows = []TenantNote{}
					}
					return rows, err
				},
			})
			web.Get(api, "/notes/{id}", web.Endpoint[TenantNoteReq, TenantNote]{
				Name: "samples.tenant_notes.get", Summary: "A note; another tenant's note does not exist for you", Tags: tags, Tenant: web.TenantRequired,
				Fails: []*errs.Error{ErrNoteNotFound},
				Run: func(ctx context.Context, in TenantNoteReq) (TenantNote, error) {
					n, err := notes.FindByID(ctx, in.ID.Value)
					if err == db.ErrNotFound {
						return TenantNote{}, ErrNoteNotFound
					}
					return n, err
				},
			})

			web.Post(api, "/ledger", web.Endpoint[AddLedgerReq, LedgerEntry]{
				Name: "samples.tenant_ledger.add", Summary: "Add a ledger entry to the tenant's own database", Tags: tags,
				Tenant: web.TenantRequired, Status: 201,
				Run: func(ctx context.Context, in AddLedgerReq) (LedgerEntry, error) {
					d, err := ledgers.For(ctx) // opens and migrates this tenant's database on first use
					if err != nil {
						return LedgerEntry{}, err
					}
					e := LedgerEntry{Memo: in.Body.Value.Memo, Amount: in.Body.Value.Amount}
					res, err := d.Exec(ctx, "INSERT INTO ledger (memo, amount) VALUES (?, ?)", e.Memo, e.Amount)
					if err != nil {
						return e, err
					}
					e.ID, _ = res.LastInsertId()
					return e, nil
				},
			})
			web.Get(api, "/ledger", web.Endpoint[web.Empty, []LedgerEntry]{
				Name: "samples.tenant_ledger.list", Summary: "The tenant's ledger, from its own database", Tags: tags, Tenant: web.TenantRequired,
				Run: func(ctx context.Context, _ web.Empty) ([]LedgerEntry, error) {
					d, err := ledgers.For(ctx)
					if err != nil {
						return nil, err
					}
					rows, err := db.QueryAll[LedgerEntry](ctx, d, "SELECT id, memo, amount FROM ledger ORDER BY id")
					if rows == nil {
						rows = []LedgerEntry{}
					}
					return rows, err
				},
			})

			web.Get(api, "/branding", web.Endpoint[web.Empty, Branding]{
				Name: "samples.tenant_branding", Summary: "The tenant's settings: common values with its own overrides", Tags: tags, Tenant: web.TenantRequired,
				Run: func(ctx context.Context, _ web.Empty) (Branding, error) {
					cfg, err := settings.For(ctx)
					if err != nil {
						return Branding{}, err
					}
					tenant, _ := tenancy.Require(ctx)
					// a per-tenant cache: the banner is built once per tenant
					if _, err := banners.c.GetOrLoad(ctx, "banner", func(context.Context) (string, error) {
						*banners.loads++
						return cfg.Name + " (" + cfg.Color + ")", nil
					}); err != nil {
						return Branding{}, err
					}
					return Branding{Tenant: tenant, Name: cfg.Name, Color: cfg.Color, Limit: cfg.Limit, BannerLoads: *banners.loads}, nil
				},
			})
		}),
	)
}
