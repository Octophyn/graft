package e2e

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
)

func TestWALCheckpointerTruncatesTheLog(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "app.db")
	d, err := db.New(db.Config{
		Driver: "sqlite", DSN: "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate",
		MaxOpenConns: 2, MaxIdleConns: 2, PingTimeout: time.Second, AcquireTimeout: time.Second, Migrate: "off",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)), "test", db.MigrationSet{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(ctx) })
	if _, err := d.Exec(ctx, "CREATE TABLE t (v TEXT)"); err != nil {
		t.Fatal(err)
	}
	for range 200 {
		if _, err := d.Exec(ctx, "INSERT INTO t VALUES (?)", "some row to grow the log"); err != nil {
			t.Fatal(err)
		}
	}
	wal := func() int64 {
		fi, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	// Automatic checkpoints copy frames back but leave the file its size.
	if wal() == 0 {
		t.Fatal("the log should have frames before the checkpoint")
	}

	c := NewWALCheckpointer(d, WALCheckpointConfig{Interval: time.Hour, Timeout: 5 * time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.checkpoint(ctx)
	if n := wal(); n != 0 {
		t.Fatalf("a TRUNCATE checkpoint empties the -wal file: %d bytes left", n)
	}
	var n int
	if err := d.QueryRow(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil || n != 200 {
		t.Fatalf("every row is in the database after the checkpoint: %d %v", n, err)
	}
}

func TestWALCheckpointerDoesNothingOffSQLiteOrWhenOff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	d, err := db.New(db.Config{Driver: "sqlite", DSN: "file:ckoff?mode=memory&cache=shared", MaxOpenConns: 1,
		PingTimeout: time.Second, AcquireTimeout: time.Second, Migrate: "off"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), "test", db.MigrationSet{})
	if err != nil {
		t.Fatal(err)
	}
	c := NewWALCheckpointer(d, WALCheckpointConfig{Interval: 0}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := c.Run(ctx); err != nil || ctx.Err() != nil {
		t.Fatalf("interval 0 returns at once: %v %v", err, ctx.Err())
	}
}
