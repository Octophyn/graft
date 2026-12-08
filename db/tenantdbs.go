package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// ErrTooManyTenants is returned when opening another tenant's database would go
// past TenantDBs' limit.
var ErrTooManyTenants = errs.Unavailable("TOO_MANY_TENANT_DATABASES", "too many tenant databases are open")

var tenantID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// TenantDBs is "database per tenant": one DB for each tenant, opened on first use
// from a DSN template, migrated when opened, and closed with the application.
// It gives the strongest isolation (no query can reach another tenant's rows,
// each can be backed up, moved or dropped alone) at the price of one pool per
// tenant; MaxOpen bounds how many.
//
//	tenant_database:
//	  driver: pgx
//	  dsn: postgres://app:secret@db/tenant_{tenant}      # {tenant} is replaced by the id
//
// The databases themselves are provisioned outside (CREATE DATABASE for
// Postgres; SQLite creates its file on first open). The tenant id comes from the
// context (the tenancy module sets it) and is validated before it is put in a
// DSN: lowercase letters, digits, '-' and '_'.
type TenantDBs struct {
	cfg        Config
	log        *slog.Logger
	profile    string
	migrations MigrationSet
	max        int
	connector  ConnectorFunc

	mu      sync.Mutex
	entries map[string]*tenantEntry
	closed  bool
}

type tenantEntry struct {
	once sync.Once
	db   *DB
	err  error
}

// TenantDBsOption customises NewTenantDBs.
type TenantDBsOption func(*TenantDBs)

// MaxTenants limits how many tenant databases may be open at once (default 100).
func MaxTenants(n int) TenantDBsOption { return func(t *TenantDBs) { t.max = n } }

// NewTenantDBs prepares the router; no database is opened until used. cfg.DSN
// must contain "{tenant}".
func NewTenantDBs(cfg Config, log *slog.Logger, profile string, migrations MigrationSet, opts ...TenantDBsOption) (*TenantDBs, error) {
	if !strings.Contains(cfg.DSN, "{tenant}") {
		return nil, errors.New("db: a database-per-tenant DSN must contain {tenant}, which is replaced by the tenant id")
	}
	if _, err := dialectFor(cfg.Driver); err != nil {
		return nil, err
	}
	t := &TenantDBs{cfg: cfg, log: log, profile: profile, migrations: migrations, max: 100, entries: map[string]*tenantEntry{}}
	for _, o := range opts {
		o(t)
	}
	return t, nil
}

// For returns the database of the tenant in ctx (ErrNoTenant if there is none).
func (t *TenantDBs) For(ctx context.Context) (*DB, error) {
	id, err := Tenant(ctx)
	if err != nil {
		return nil, err
	}
	return t.ForTenant(ctx, id)
}

// ForTenant returns a tenant's database, opening and migrating it on first use.
// Concurrent first uses share one open. A failed open is reported to the callers
// that waited for it and retried by the next.
func (t *TenantDBs) ForTenant(ctx context.Context, id string) (*DB, error) {
	if !tenantID.MatchString(id) {
		return nil, errs.BadRequest("INVALID_TENANT", "the tenant id is not valid")
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errTenantsClosed
	}
	e := t.entries[id]
	if e == nil {
		if len(t.entries) >= t.max {
			t.mu.Unlock()
			return nil, ErrTooManyTenants.With("limit", t.max)
		}
		e = &tenantEntry{}
		t.entries[id] = e
	}
	t.mu.Unlock()

	e.once.Do(func() { e.db, e.err = t.open(ctx, id) })
	if e.err != nil {
		t.mu.Lock()
		if t.entries[id] == e {
			delete(t.entries, id) // let the next caller try again
		}
		t.mu.Unlock()
		return nil, e.err
	}
	return e.db, nil
}

func (t *TenantDBs) open(ctx context.Context, id string) (*DB, error) {
	cfg := t.cfg
	cfg.DSN = strings.ReplaceAll(cfg.DSN, "{tenant}", id)
	conn, err := connectorFor(t.connector, ConnectInput{Datasource: "tenant", Tenant: id, Config: cfg})
	if err != nil {
		return nil, fmt.Errorf("db: opening the database of tenant %q: %w", id, err)
	}
	d, err := openDB(cfg, t.log.With("tenant", id), t.profile, t.migrations, conn)
	if err != nil {
		return nil, fmt.Errorf("db: opening the database of tenant %q: %w", id, err)
	}
	if err := d.Start(graft.Untraced(ctx)); err != nil {
		_ = d.Stop(ctx)
		return nil, fmt.Errorf("db: starting the database of tenant %q: %w", id, err)
	}
	t.log.Info("tenant database opened", "tenant", id)
	return d, nil
}

// Open lists the tenants whose database is open, sorted.
func (t *TenantDBs) Open() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for id, e := range t.entries {
		if e.db != nil {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Stop closes every tenant database.
func (t *TenantDBs) Stop(ctx context.Context) error {
	t.mu.Lock()
	t.closed = true
	entries := t.entries
	t.entries = map[string]*tenantEntry{}
	t.mu.Unlock()
	var errs []error
	for id, e := range entries {
		// An open in flight finishes first (Once.Do waits for it), so its
		// database is closed here rather than left open after Stop; an open
		// not yet started will not start.
		e.once.Do(func() { e.err = errTenantsClosed })
		if e.db != nil {
			if err := e.db.Stop(ctx); err != nil {
				errs = append(errs, fmt.Errorf("tenant %q: %w", id, err))
			}
		}
	}
	return errors.Join(errs...)
}

var errTenantsClosed = errors.New("db: the tenant databases are closed")

// HealthName implements graft.HealthChecker.
func (t *TenantDBs) HealthName() string { return "tenant-databases" }

// HealthCheck implements graft.HealthChecker: every open tenant database must
// answer a ping.
func (t *TenantDBs) HealthCheck(ctx context.Context) error {
	t.mu.Lock()
	var dbs []*DB
	for _, e := range t.entries {
		if e.db != nil {
			dbs = append(dbs, e.db)
		}
	}
	t.mu.Unlock()
	for _, d := range dbs {
		if err := d.HealthCheck(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Metrics implements graft.MetricsSource.
func (t *TenantDBs) Metrics() []graft.MetricSample {
	return []graft.MetricSample{{Name: "graft_tenant_databases_open", Help: "Tenant databases currently open.", Kind: graft.Gauge, Value: float64(len(t.Open()))}}
}
