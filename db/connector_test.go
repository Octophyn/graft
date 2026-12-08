package db

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	msqlite "modernc.org/sqlite"
)

// countingConnector opens SQLite connections and counts them, standing in for
// a connector that fetches a token or a rotated password per connection.
type countingConnector struct {
	dsn   string
	conns *atomic.Int32
}

func (c countingConnector) Connect(context.Context) (driver.Conn, error) {
	c.conns.Add(1)
	return (&msqlite.Driver{}).Open(c.dsn)
}

func (countingConnector) Driver() driver.Driver { return &msqlite.Driver{} }

type connectorLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *connectorLog) fn(conns *atomic.Int32) ConnectorFunc {
	return func(in ConnectInput) (driver.Connector, error) {
		l.mu.Lock()
		l.seen = append(l.seen, in.Datasource+"/"+in.Tenant)
		l.mu.Unlock()
		return countingConnector{dsn: in.Config.DSN, conns: conns}, nil
	}
}

func TestWithConnectorOpensEveryDatabaseThroughIt(t *testing.T) {
	var conns, own atomic.Int32
	var all, reporting connectorLog
	ds, _, err := startApp(t, dsConfig(map[string]any{
		"audit": map[string]any{"driver": "sqlite", "dsn": fmt.Sprintf("file:ds%d?mode=memory&cache=shared", dbSeq.Add(1))}}),
		WithConnector(all.fn(&conns)),
		WithDatasource("reporting", DatasourceConnector(reporting.fn(&own))),
		WithDatasource("audit"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, name := range []string{"default", "reporting", "audit"} {
		if _, err := ds.MustGet(name).Exec(ctx, "CREATE TABLE t (id INTEGER)"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if got := strings.Join(all.seen, ","); got != "default/,audit/" {
		t.Fatalf("WithConnector was asked for %q; want the default database and audit, not reporting", got)
	}
	if got := strings.Join(reporting.seen, ","); got != "reporting/" {
		t.Fatalf("DatasourceConnector was asked for %q", got)
	}
	if conns.Load() == 0 || own.Load() == 0 {
		t.Fatalf("connections were not opened through the connectors: %d, %d", conns.Load(), own.Load())
	}
}

func TestConnectorErrorsFailStartup(t *testing.T) {
	_, _, err := startApp(t, dsConfig(nil), WithConnector(func(ConnectInput) (driver.Connector, error) {
		return nil, errors.New("secret manager unreachable")
	}))
	if err == nil || !strings.Contains(err.Error(), `connector for datasource "default": secret manager unreachable`) {
		t.Fatalf("%v", err)
	}
	_, _, err = startApp(t, dsConfig(nil), WithConnector(func(ConnectInput) (driver.Connector, error) { return nil, nil }))
	if err == nil || !strings.Contains(err.Error(), "returned no connector") {
		t.Fatalf("%v", err)
	}
}

func TestTenantConnectorSeesTheTenant(t *testing.T) {
	var conns atomic.Int32
	var log connectorLog
	tdb, err := NewTenantDBs(Config{Driver: "sqlite", DSN: fmt.Sprintf("file:tenant_{tenant}_%d?mode=memory&cache=shared", dbSeq.Add(1)),
		MaxOpenConns: 2, MaxIdleConns: 2, PingTimeout: 1e9}, quiet, "dev", MigrationSet{}, TenantConnector(log.fn(&conns)))
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Stop(context.Background())
	for _, id := range []string{"acme", "globex"} {
		d, err := tdb.ForTenant(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(context.Background(), "CREATE TABLE t (id INTEGER)"); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(log.seen, ","); got != "tenant/acme,tenant/globex" {
		t.Fatalf("TenantConnector was asked for %q", got)
	}
}

// A tenant database whose open is still in flight when Stop runs is closed by
// Stop once the open finishes, not left open after it.
func TestTenantOpenInFlightDuringStopIsClosed(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	connect := func(in ConnectInput) (driver.Connector, error) {
		close(entered)
		<-release
		probe, err := stdsql.Open("sqlite", in.Config.DSN)
		if err != nil {
			return nil, err
		}
		drv := probe.Driver()
		_ = probe.Close()
		return dsnConnector{dsn: in.Config.DSN, drv: drv}, nil
	}
	tdb, err := NewTenantDBs(Config{Driver: "sqlite", DSN: fmt.Sprintf("file:inflight_{tenant}_%d?mode=memory&cache=shared", dbSeq.Add(1)),
		MaxOpenConns: 2, MaxIdleConns: 2, PingTimeout: 1e9}, quiet, "dev", MigrationSet{}, TenantConnector(connect))
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		d   *DB
		err error
	}
	opened := make(chan result, 1)
	go func() {
		d, err := tdb.ForTenant(context.Background(), "acme")
		opened <- result{d, err}
	}()
	<-entered // the open is in flight
	stopped := make(chan error, 1)
	go func() { stopped <- tdb.Stop(context.Background()) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while an open was in flight: that database would be left open")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	r := <-opened
	if r.err != nil {
		t.Fatalf("the open in flight: %v", r.err)
	}
	if err := r.d.Pool().Ping(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("the database opened during Stop is still open: %v", err)
	}
	if _, err := tdb.ForTenant(context.Background(), "globex"); err == nil {
		t.Fatal("no database opens after Stop")
	}
}
