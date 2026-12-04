package db

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"sync/atomic"

	"github.com/Octophyn/graft/config"
)

// rotatingConnector is what sql.Open does (the driver's connector for a DSN,
// or Open(dsn) for drivers without one), with a DSN that can change: when a
// secret in it is rotated, connections opened from then on use the new one.
// Connections already open finish their work (ConnMaxLifetime retires them).
type rotatingConnector struct {
	drv  driver.Driver
	mu   sync.Mutex
	dsn  string
	cur  atomic.Pointer[driver.Connector]
	made []driver.Connector // every connector created, closed with the database
	refs atomic.Int32       // the pool and the health pool share it
}

func newRotatingConnector(driverName, dsn string) (*rotatingConnector, error) {
	probe, err := stdsql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	drv := probe.Driver()
	_ = probe.Close()
	r := &rotatingConnector{drv: drv}
	if err := r.set(dsn); err != nil {
		return nil, err
	}
	r.refs.Store(2)
	return r, nil
}

func (r *rotatingConnector) set(dsn string) error {
	var c driver.Connector = dsnConnector{dsn: dsn, drv: r.drv}
	if dc, ok := r.drv.(driver.DriverContext); ok {
		var err error
		if c, err = dc.OpenConnector(dsn); err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.dsn = dsn
	r.made = append(r.made, c)
	r.mu.Unlock()
	r.cur.Store(&c)
	return nil
}

func (r *rotatingConnector) current() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dsn
}

// Connect implements driver.Connector.
func (r *rotatingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	return (*r.cur.Load()).Connect(ctx)
}

// Driver implements driver.Connector.
func (r *rotatingConnector) Driver() driver.Driver { return r.drv }

// Close closes the driver's connectors once both pools are closed, as
// sql.DB.Close does for a connector it opened.
func (r *rotatingConnector) Close() error {
	if r.refs.Add(-1) > 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for _, c := range r.made {
		if cl, ok := c.(io.Closer); ok {
			errs = append(errs, cl.Close())
		}
	}
	return errors.Join(errs...)
}

// dsnConnector is database/sql's own fallback for drivers without
// DriverContext.
type dsnConnector struct {
	dsn string
	drv driver.Driver
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.drv.Open(c.dsn) }
func (c dsnConnector) Driver() driver.Driver                        { return c.drv }

// followRotation switches d to the DSN rebind returns whenever a secret it is
// built from is rotated. It does nothing for a database opened through a
// connector of the application's own (WithConnector), which fetches its
// credentials itself.
func (d *DB) followRotation(raw *config.Config, rebind func() (Config, error)) {
	if d.rotator == nil || raw == nil {
		return
	}
	raw.OnSecretRotation(func(config.SecretRotation) {
		cfg, err := rebind()
		if err != nil {
			d.log.Error("database: rotated settings rejected; keeping the current connection settings", "error", err)
			return
		}
		if cfg.DSN == d.rotator.current() {
			return
		}
		if err := d.rotator.set(cfg.DSN); err != nil {
			d.log.Error("database: the rotated DSN cannot be used; keeping the current one", "error", err)
			return
		}
		// Idle connections were opened with the old credentials: close them now
		// (busy ones finish and are retired by conn_max_lifetime).
		for _, p := range []struct {
			db   *stdsql.DB
			idle int
		}{{d.pool, d.cfg.MaxIdleConns}, {d.health, 1}} {
			p.db.SetMaxIdleConns(0)
			p.db.SetMaxIdleConns(p.idle)
		}
		d.log.Info("database: credentials rotated; new connections use them")
	})
}
