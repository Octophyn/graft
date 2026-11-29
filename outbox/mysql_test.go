package outbox

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"

	_ "github.com/go-sql-driver/mysql"
)

var mysqlSeq atomic.Int64

// mysqlDB gives each test a database of its own on the MySQL server in dsn
// (any database in it is replaced), so the tests do not see each other's rows.
// GRAFT_OUTBOX_MYSQL_DSN is set by make integration.
func mysqlDB(t *testing.T, dsn string) *db.DB {
	t.Helper()
	admin := openMySQL(t, dsn)
	name := fmt.Sprintf("graft_outbox_%d_%d", time.Now().UnixNano()%1e9, mysqlSeq.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP DATABASE "+name) })
	slash, q := strings.LastIndex(dsn, "/"), strings.Index(dsn, "?")
	if q < 0 {
		q = len(dsn)
	}
	d := openMySQL(t, dsn[:slash+1]+name+dsn[q:])
	if _, err := d.Exec(ctx, "CREATE TABLE orders (id INTEGER PRIMARY KEY, note LONGTEXT)"); err != nil {
		t.Fatal(err)
	}
	return d
}

func openMySQL(t *testing.T, dsn string) *db.DB {
	t.Helper()
	d, err := db.New(db.Config{Driver: "mysql", DSN: dsn, MaxOpenConns: 8, MaxIdleConns: 8, PingTimeout: 5 * time.Second,
		Migrate: "off", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour}, quiet, "test", db.MigrationSet{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(ctx) })
	return d
}

// A body far beyond 64 KB (MySQL's TEXT) is stored and relayed intact, on
// every database the tests run against.
func TestALargeMessageIsRelayedIntact(t *testing.T) {
	r := newRig(t, nil)
	got := r.listen(t, "g")
	r.relay(t)
	note := strings.Repeat("0123456789abcdef", 1<<16) // 1 MiB
	if err := r.save(ctx, 1, note); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the relayed message", func() bool { return got.count() == 1 })
	if m := got.msgs[0]; !strings.Contains(string(m.Body), note) {
		t.Fatalf("the body must arrive whole: %d bytes", len(m.Body))
	}
}
