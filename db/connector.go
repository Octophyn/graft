package db

import (
	"database/sql/driver"
	"fmt"
)

// ConnectorFunc builds the database/sql connector a database opens its
// connections with, for when a driver name and a DSN are not enough:
//
//   - cloud IAM sign-in (AWS RDS, Google Cloud SQL, Azure Entra ID), where each
//     new connection needs a fresh token as its password;
//   - passwords read from a secret manager and rotated while the application runs;
//   - TLS with a private CA or client certificates where the driver needs code
//     for it (MySQL's custom TLS configurations);
//   - a custom dialer (a proxy, a Unix socket, an SSH tunnel), or a vendor's
//     connector library.
//
// It is called once per database, when the database is created; the
// connector it returns is then asked for every new pooled connection, so a
// connector that fetches a token there keeps working as tokens expire.
// The configured driver still selects the SQL dialect, and the DSN is passed
// along in in.Config for the connector to use or ignore.
//
//	db.Module(db.WithConnector(func(in db.ConnectInput) (driver.Connector, error) {
//	    pc, err := pgx.ParseConfig(in.Config.DSN)
//	    if err != nil {
//	        return nil, err
//	    }
//	    return stdlib.GetConnector(*pc, stdlib.OptionBeforeConnect(
//	        func(ctx context.Context, c *pgx.ConnConfig) error {
//	            c.Password, err = rdsToken(ctx, c.Host, c.User)
//	            return err
//	        })), nil
//	}))
//
// Experimental: new; it may change in a minor release until it has been used for a while.
type ConnectorFunc func(in ConnectInput) (driver.Connector, error)

// ConnectInput is what a ConnectorFunc receives.
//
// Experimental: new; it may change in a minor release until it has been used for a while.
type ConnectInput struct {
	// Datasource is "default" for the database section, a name declared with
	// WithDatasource, or the TenantDBs' datasource for a tenant database.
	Datasource string
	// Tenant is the tenant id for a database opened by TenantDBs, and empty
	// otherwise.
	Tenant string
	// Config is the database's settings; for a tenant database, {tenant} in
	// its DSN is already replaced.
	Config Config
}

// WithConnector opens every database the module creates (the default one and
// those declared with WithDatasource) through connectors from f, instead of
// sql.Open(driver, dsn). in.Datasource tells them apart; a datasource with
// DatasourceConnector uses its own.
//
// Experimental: new; it may change in a minor release until it has been used for a while.
func WithConnector(f ConnectorFunc) ModuleOption {
	if f == nil {
		panic("db: WithConnector needs a function")
	}
	return func(o *moduleOpts) { o.connector = f }
}

// DatasourceConnector opens one datasource through connectors from f; it wins
// over WithConnector.
//
// Experimental: new; it may change in a minor release until it has been used for a while.
func DatasourceConnector(f ConnectorFunc) DatasourceOption {
	if f == nil {
		panic("db: DatasourceConnector needs a function")
	}
	return func(s *datasourceSpec) { s.connector = f }
}

// TenantConnector opens each tenant's database through connectors from f;
// in.Tenant is the tenant id.
//
// Experimental: new; it may change in a minor release until it has been used for a while.
func TenantConnector(f ConnectorFunc) TenantDBsOption {
	if f == nil {
		panic("db: TenantConnector needs a function")
	}
	return func(t *TenantDBs) { t.connector = f }
}

// connectorFor calls f for one database; a nil f means sql.Open.
func connectorFor(f ConnectorFunc, in ConnectInput) (driver.Connector, error) {
	if f == nil {
		return nil, nil
	}
	c, err := f(in)
	if err != nil {
		return nil, fmt.Errorf("db: connector for datasource %q: %w", in.Datasource, err)
	}
	if c == nil {
		return nil, fmt.Errorf("db: the connector function for datasource %q returned no connector", in.Datasource)
	}
	return c, nil
}
