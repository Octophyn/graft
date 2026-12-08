package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// DefaultDatasource is the name of the database configured by the "database"
// section (the *DB that Module provides).
const DefaultDatasource = "default"

var datasourceName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// DatasourceOption customises WithDatasource.
type DatasourceOption func(*datasourceSpec)

type datasourceSpec struct {
	migrations MigrationSet
	cfg        *Config
	connector  ConnectorFunc
	queries    []querySource
}

// DatasourceConfig supplies one extra datasource's settings in code instead of
// "database.datasources.<name>". Zero fields take the usual defaults and a value
// set here wins over the config file, environment and flags.
//
//	db.WithDatasource("reporting", db.DatasourceConfig(db.Config{Driver: "pgx", DSN: replicaDSN}))
func DatasourceConfig(c Config) DatasourceOption { return func(s *datasourceSpec) { s.cfg = &c } }

// values lists the fields set in code as config keys, so they bind through the
// normal defaults and validation.
func (c Config) values() map[string]any {
	m := map[string]any{}
	set := func(k string, v any, ok bool) {
		if ok {
			m[k] = v
		}
	}
	set("driver", c.Driver, c.Driver != "")
	set("dsn", c.DSN, c.DSN != "")
	set("max_open_conns", c.MaxOpenConns, c.MaxOpenConns != 0)
	set("max_idle_conns", c.MaxIdleConns, c.MaxIdleConns != 0)
	set("conn_max_lifetime", c.ConnMaxLifetime.String(), c.ConnMaxLifetime != 0)
	set("conn_max_idle_time", c.ConnMaxIdleTime.String(), c.ConnMaxIdleTime != 0)
	set("ping_timeout", c.PingTimeout.String(), c.PingTimeout != 0)
	set("acquire_timeout", c.AcquireTimeout.String(), c.AcquireTimeout != 0)
	set("migrate", c.Migrate, c.Migrate != "")
	set("migrate_lock_timeout", c.MigrateLockTimeout.String(), c.MigrateLockTimeout != 0)
	return m
}

// DatasourceMigrations embeds versioned SQL migrations for one extra
// datasource, applied when it starts (subject to its "migrate" setting).
func DatasourceMigrations(fsys fs.FS, dir string) DatasourceOption {
	return func(s *datasourceSpec) { s.migrations = MigrationSet{FS: fsys, Dir: dir} }
}

// WithDatasource declares an additional database, for example a read replica
// or a reporting store. Its connection settings are read from
// "database.datasources.<name>" and have the same fields as the "database"
// section (driver, dsn, pool sizes...), so each datasource can use a different
// database engine. Get it by name from Datasources.
//
//	db.Module(db.WithDatasource("reporting"))
//
//	database:
//	  driver: pgx
//	  dsn: postgres://app@primary/app
//	  datasources:
//	    reporting:
//	      driver: pgx
//	      dsn: postgres://app@replica/app
//
// Declared datasources are connected (and migrated) at startup: a bad or
// missing setting fails the application before it serves traffic.
func WithDatasource(name string, opts ...DatasourceOption) ModuleOption {
	return func(o *moduleOpts) {
		var s datasourceSpec
		for _, opt := range opts {
			opt(&s)
		}
		if o.datasources == nil {
			o.datasources = map[string]datasourceSpec{}
		}
		if _, dup := o.datasources[name]; dup {
			o.errs = append(o.errs, fmt.Errorf("db: datasource %q is declared twice", name))
		}
		o.datasources[name] = s
	}
}

// WithDialect registers the SQL dialect for a database/sql driver name Graft
// does not know, so config can select that driver:
//
//	db.Module(db.WithDialect("clickhouse", myDialect{}))
//
// It is RegisterDialect called when the module is built: driver names are per
// process (as in database/sql), so the dialect applies to every database that
// uses the driver.
func WithDialect(driver string, d Dialect) ModuleOption {
	if driver == "" || d == nil {
		panic("db: WithDialect needs a driver name and a dialect")
	}
	return func(o *moduleOpts) { o.dialects = append(o.dialects, dialectReg{driver, d}) }
}

type dialectReg struct {
	driver  string
	dialect Dialect
}

// DatasourceSet is what Module collected from its options.
//
// Internal: exported so the module can inject it into NewDatasources.
type DatasourceSet struct {
	specs     map[string]datasourceSpec
	errs      []error
	connector ConnectorFunc
}

// Datasources is the registry of databases: the default one plus any declared
// with WithDatasource. Inject it where a module needs a database other than
// the default:
//
//	func NewReports(ds *db.Datasources) (*Reports, error) {
//	    d, err := ds.Get("reporting")
//	    ...
//	}
//
// It is a lifecycle component: it connects and migrates the declared
// datasources when the application starts and closes them when it stops, and
// it reports their health and pool metrics (labelled by datasource) to the
// actuator.
type Datasources struct {
	def  *DB
	dbs  map[string]*DB
	logs *slog.Logger
}

// NewDatasources builds the declared datasources from configuration. No
// connection is made until Start.
//
// Experimental: the parameters follow what the module wires together and may change in a minor release; use Module.
func NewDatasources(raw *config.Config, log *slog.Logger, info graft.Info, def *DB, set DatasourceSet) (*Datasources, error) {
	if err := errors.Join(set.errs...); err != nil {
		return nil, err
	}
	ds := &Datasources{def: def, dbs: map[string]*DB{}, logs: log}
	for _, name := range sortedKeys(set.specs) {
		if name == DefaultDatasource || !datasourceName.MatchString(name) {
			return nil, fmt.Errorf("db: invalid datasource name %q: use lowercase letters, digits, '-' and '_' ('%s' is the database section)", name, DefaultDatasource)
		}
		section := "database.datasources." + name
		src := raw
		if c := set.specs[name].cfg; c != nil {
			src = raw.Override(map[string]any{"database": map[string]any{"datasources": map[string]any{name: c.values()}}}, "code")
		}
		cfg, err := config.Bind[Config](src, section)
		if err != nil {
			return nil, fmt.Errorf("db: datasource %q is declared in code but not configured properly: %w", name, err)
		}
		f := set.specs[name].connector
		if f == nil {
			f = set.connector
		}
		conn, err := connectorFor(f, ConnectInput{Datasource: name, Config: cfg})
		if err != nil {
			ds.closeAll()
			return nil, err
		}
		d, err := openDB(cfg, log.With("datasource", name), info.Profile, set.specs[name].migrations, conn)
		if err != nil {
			ds.closeAll()
			return nil, fmt.Errorf("db: datasource %q: %w", name, err)
		}
		for _, q := range set.specs[name].queries {
			if err := d.LoadQueries(q.fsys, q.dir); err != nil {
				_ = d.Close() // not in ds.dbs yet: closeAll would miss it
				ds.closeAll()
				return nil, fmt.Errorf("db: datasource %q: %w", name, err)
			}
		}
		d.followRotation(raw, func() (Config, error) { return config.Bind[Config](src, section) })
		ds.dbs[name] = d
	}
	return ds, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Get returns the database called name; "default" is the *DB that Module
// provides. An unknown name lists the available ones.
func (ds *Datasources) Get(name string) (*DB, error) {
	name = strings.ToLower(name)
	if name == DefaultDatasource {
		return ds.def, nil
	}
	if d, ok := ds.dbs[name]; ok {
		return d, nil
	}
	return nil, fmt.Errorf("db: no datasource %q (available: %s); declare it with db.WithDatasource", name, strings.Join(ds.Names(), ", "))
}

// MustGet is Get that panics on an unknown name, for wiring code.
func (ds *Datasources) MustGet(name string) *DB {
	d, err := ds.Get(name)
	if err != nil {
		panic(err)
	}
	return d
}

// Names lists the available datasources, "default" first.
func (ds *Datasources) Names() []string {
	return append([]string{DefaultDatasource}, sortedKeys(ds.dbs)...)
}

// Start connects and migrates every declared datasource.
func (ds *Datasources) Start(ctx context.Context) error {
	for _, name := range sortedKeys(ds.dbs) {
		if err := ds.dbs[name].Start(ctx); err != nil {
			return fmt.Errorf("datasource %q: %w", name, err)
		}
	}
	return nil
}

// Stop closes the declared datasources (the default one is closed by its own
// lifecycle).
func (ds *Datasources) Stop(context.Context) error { return ds.closeAll() }

// Close closes every declared datasource's pools, as Stop does; safe to call
// more than once (a failed startup releases them through it).
func (ds *Datasources) Close() error { return ds.closeAll() }

func (ds *Datasources) closeAll() error {
	var errs []error
	for name, d := range ds.dbs {
		_ = d.health.Close()
		if err := d.pool.Close(); err != nil {
			errs = append(errs, fmt.Errorf("datasource %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// HealthName implements graft.HealthChecker.
func (ds *Datasources) HealthName() string { return "datasources" }

// HealthCheck implements graft.HealthChecker: every declared datasource must
// answer a ping. (The default database reports its own health.)
func (ds *Datasources) HealthCheck(ctx context.Context) error {
	var errs []error
	for _, name := range sortedKeys(ds.dbs) {
		if err := ds.dbs[name].HealthCheck(ctx); err != nil {
			errs = append(errs, fmt.Errorf("datasource %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// Metrics implements graft.MetricsSource: the pool metrics of each declared
// datasource, labelled with its name.
func (ds *Datasources) Metrics() []graft.MetricSample {
	var out []graft.MetricSample
	for _, name := range sortedKeys(ds.dbs) {
		for _, s := range ds.dbs[name].Metrics() {
			labels := make(map[string]string, len(s.Labels)+1)
			for k, v := range s.Labels {
				labels[k] = v
			}
			labels["datasource"] = name
			s.Labels = labels
			out = append(out, s)
		}
	}
	return out
}
