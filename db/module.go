package db

import (
	"io/fs"
	"log/slog"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// ModuleOption customises Module.
type ModuleOption func(*moduleOpts)

type moduleOpts struct {
	migrations  MigrationSet
	datasources map[string]datasourceSpec
	dialects    []dialectReg
	errs        []error
	cfg         *Config
	connector   ConnectorFunc
	queries     []querySource
}

// WithConfig supplies the default database's settings in code instead of the
// "database" section. Fields left at their zero value take the usual defaults
// (pool sizes, timeouts, migrate "auto"), required fields are still validated,
// and a value set here wins over the config file, environment and flags.
//
//	db.Module(db.WithConfig(db.Config{Driver: "pgx", DSN: os.Getenv("DB_DSN")}))
func WithConfig(c Config) ModuleOption { return func(o *moduleOpts) { o.cfg = &c } }

// WithMigrations embeds versioned SQL migrations (see MigrationSet).
func WithMigrations(fsys fs.FS, dir string) ModuleOption {
	return func(o *moduleOpts) { o.migrations = MigrationSet{FS: fsys, Dir: dir} }
}

// Module provides Config (section "database"), *DB and *Datasources (the
// default database plus any declared with WithDatasource).
//
// Register it before modules that use the database at startup (and before
// web.Module): components start in registration order, so the database is
// connected and migrated before the server accepts traffic.
func Module(opts ...ModuleOption) graft.Module {
	var o moduleOpts
	for _, opt := range opts {
		opt(&o)
	}
	for _, d := range o.dialects {
		RegisterDialect(d.driver, d.dialect)
	}
	cfgItem := graft.ProvideConfig[Config]("database")
	if o.cfg != nil {
		code := *o.cfg
		cfgItem = graft.Provide(func(raw *config.Config) (Config, error) {
			return config.Bind[Config](raw.Override(map[string]any{"database": code.values()}, "code"), "database")
		})
	}
	return graft.NewModule("db",
		cfgItem,
		graft.Supply(o.migrations, DatasourceSet{specs: o.datasources, errs: o.errs, connector: o.connector}),
		graft.Provide(func(cfg Config, raw *config.Config, log *slog.Logger, info graft.Info, set MigrationSet) (*DB, error) {
			conn, err := connectorFor(o.connector, ConnectInput{Datasource: DefaultDatasource, Config: cfg})
			if err != nil {
				return nil, err
			}
			d, err := openDB(cfg, log, info.Profile, set, conn)
			if err != nil {
				return nil, err
			}
			for _, q := range o.queries {
				if err := d.LoadQueries(q.fsys, q.dir); err != nil {
					_ = d.Close() // the constructor fails: nothing else would close the pools
					return nil, err
				}
			}
			d.followRotation(raw, func() (Config, error) {
				if o.cfg != nil {
					return config.Bind[Config](raw.Override(map[string]any{"database": o.cfg.values()}, "code"), "database")
				}
				return config.Bind[Config](raw, "database")
			})
			return d, nil
		}),
		graft.Provide(NewDatasources),
	)
}
