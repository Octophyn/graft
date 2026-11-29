package e2e

// Pluggable backends - several databases, brokers and caches, chosen by configuration.
//
//   - db.WithDatasource("reporting") declares a second database. Its connection comes from
//     database.datasources.reporting.* in config.yaml, so it can be a different engine from the
//     main database; *db.Datasources hands it out by name and runs its own migrations.
//   - messaging.brokers.audit.* defines a second broker with its own driver. *messaging.Brokers
//     gives its publisher and its consumers; here a memory broker, but kafka/nats in prod is only
//     a config change (and registering kafka.Driver() / nats.Driver() in main.go).
//   - cache.Typed returns a cache served by whatever cache.driver says (memory here, redis by
//     config), tuned per cache under cache.caches.<name>.
//
// Flow: POST /backends/audit publishes an event to the "audit" broker; its consumer writes a row
// to the "reporting" database; GET /backends/audit/count reads the count through the cache.
// The audit write also invalidates the cached count.

import (
	"context"
	"embed"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/web"
)

//go:embed reportingmigrations/*.sql
var reportingMigrationFiles embed.FS

// reportingDatasource declares the extra database (see dbModule).
func reportingDatasource() db.ModuleOption {
	return db.WithDatasource("reporting", db.DatasourceMigrations(reportingMigrationFiles, "reportingmigrations"))
}

type AuditEvent struct {
	Actor  string `json:"actor"`
	Action string `json:"action"`
}

// AuditEventTopic is published to the named "audit" broker, not the default one.
var AuditEventTopic = messaging.NewTopic[AuditEvent]("audit.events")

func (e *AuditEvent) Fields() []web.Decl {
	return []web.Decl{web.Field(&e.Actor).Required().MaxLen(100), web.Field(&e.Action).Required().MaxLen(100)}
}

type AuditReq struct{ Body web.Body[AuditEvent] }

type AuditCount struct {
	Count      int    `json:"count"`
	CacheDrv   string `json:"cache_driver"`
	Datasource string `json:"datasource"`
}

type BackendsView struct {
	CacheDriver string   `json:"cache_driver"`
	Datasources []string `json:"datasources"`
	Brokers     []string `json:"brokers"`
}

// auditService reads the reporting database through a cache.
type auditService struct {
	reporting *db.DB
	counts    cache.Cache[string, int]
}

func newAuditService(ds *db.Datasources, caches *cache.Manager) (*auditService, error) {
	reporting, err := ds.Get("reporting")
	if err != nil {
		return nil, err
	}
	counts, err := cache.Typed[string, int](caches, "audit-counts", cache.TTL(5*time.Second))
	if err != nil {
		return nil, err
	}
	return &auditService{reporting: reporting, counts: counts}, nil
}

func (s *auditService) count(ctx context.Context) (int, error) {
	return s.counts.GetOrLoad(ctx, "all", func(ctx context.Context) (int, error) {
		var n int
		err := s.reporting.QueryRow(ctx, "SELECT COUNT(*) FROM audit_events").Scan(&n)
		return n, err
	})
}

func (s *auditService) record(ctx context.Context, e AuditEvent) error {
	if _, err := s.reporting.Exec(ctx, "INSERT INTO audit_events (actor, action) VALUES (?, ?)", e.Actor, e.Action); err != nil {
		return err
	}
	return s.counts.Delete(ctx, "all")
}

func BackendsSampleModule() graft.Module {
	return graft.NewModule("samples-backends",
		graft.Provide(newAuditService),
		// The audit consumer runs on the "audit" broker and writes to the "reporting" database.
		// Consumers for a named broker are requested during wiring, before the app starts.
		graft.Invoke(func(b *messaging.Brokers, s *auditService) error {
			c, err := b.Consumers("audit")
			if err != nil {
				return err
			}
			messaging.Subscribe(c, AuditEventTopic, "audit-writer",
				func(ctx context.Context, e AuditEvent) error { return s.record(ctx, e) })
			return nil
		}),
		graft.Invoke(func(r *web.Router, s *auditService, b *messaging.Brokers, ds *db.Datasources, cfg cache.Config) {
			api := r.Group("/api/v1/samples")

			web.Get(api, "/backends", web.Endpoint[web.Empty, BackendsView]{
				Name: "samples.backends", Summary: "Which cache driver, databases and brokers this instance uses", Tags: []string{"backends"},
				Run: func(context.Context, web.Empty) (BackendsView, error) {
					return BackendsView{CacheDriver: cfg.Driver, Datasources: ds.Names(), Brokers: b.Names()}, nil
				},
			})

			web.Post(api, "/backends/audit", web.Endpoint[AuditReq, web.Empty]{
				Name: "samples.backends_audit", Summary: "Publish an audit event to the named audit broker (consumed into the reporting database)",
				Tags: []string{"backends"}, Status: 202, Public: true,
				Run: func(ctx context.Context, req AuditReq) (web.Empty, error) {
					audit, err := b.Get("audit")
					if err != nil {
						return web.Empty{}, errs.Unavailable("AUDIT_UNAVAILABLE", "the audit broker is not available")
					}
					return web.Empty{}, AuditEventTopic.Publish(ctx, audit, req.Body.Value)
				},
			})

			web.Get(api, "/backends/audit/count", web.Endpoint[web.Empty, AuditCount]{
				Name: "samples.backends_audit_count", Summary: "Audit events in the reporting database, read through the cache", Tags: []string{"backends"},
				Run: func(ctx context.Context, _ web.Empty) (AuditCount, error) {
					n, err := s.count(ctx)
					return AuditCount{Count: n, CacheDrv: cfg.Driver, Datasource: "reporting"}, err
				},
			})
		}),
	)
}
