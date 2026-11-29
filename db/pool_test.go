package db

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Octophyn/graft/errs"
)

// saturate takes every pooled connection and returns a release func.
func saturate(t *testing.T, d *DB) func() {
	t.Helper()
	var conns []interface{ Close() error }
	for i := 0; i < d.cfg.MaxOpenConns; i++ {
		c, err := d.pool.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	return func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}
}

func TestSaturatedPoolFailsFastWith503(t *testing.T) {
	d := kv(t)
	d.cfg.AcquireTimeout = 80 * time.Millisecond
	release := saturate(t, d)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	calls := map[string]func() error{
		"exec":  func() error { _, err := d.Exec(ctx, "SELECT 1"); return err },
		"query": func() error { _, err := d.Query(ctx, "SELECT 1"); return err },
		"tx":    func() error { return d.Tx(ctx, func(context.Context) error { return nil }) },
	}
	for name, call := range calls {
		start := time.Now()
		err := call()
		if !errors.Is(err, ErrPoolTimeout) {
			t.Fatalf("%s: want ErrPoolTimeout, got %v", name, err)
		}
		if el := time.Since(start); el > time.Second {
			t.Fatalf("%s: took %s, want about the acquire timeout", name, el)
		}
		var h interface{ Headers() http.Header }
		if !errors.As(err, &h) || h.Headers().Get("Retry-After") == "" {
			t.Fatalf("%s: want a Retry-After header", name)
		}
		var e *errs.Error
		if !errors.As(err, &e) || e.HTTPStatus != http.StatusServiceUnavailable || !e.Retryable {
			t.Fatalf("%s: want a retryable 503, got %v", name, err)
		}
	}
}

func TestCallerDeadlineIsNotReportedAsPoolTimeout(t *testing.T) {
	d := kv(t)
	d.cfg.AcquireTimeout = 5 * time.Second
	release := saturate(t, d)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := d.Exec(ctx, "SELECT 1")
	if errors.Is(err, ErrPoolTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the caller's own deadline must surface as such, got %v", err)
	}
}

func TestPoolWaitSucceedsWhenAConnectionFrees(t *testing.T) {
	d := kv(t)
	d.cfg.AcquireTimeout = 2 * time.Second
	release := saturate(t, d)
	go func() { time.Sleep(100 * time.Millisecond); release() }()
	if _, err := d.Exec(context.Background(), "SELECT 1"); err != nil {
		t.Fatalf("a connection freed within the timeout, want success, got %v", err)
	}
}

func TestHealthCheckWorksWhilePoolIsSaturated(t *testing.T) {
	d := kv(t)
	release := saturate(t, d)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := d.HealthCheck(ctx); err != nil {
		t.Fatalf("health must not queue behind the pool: %v", err)
	}
}

func TestRepositoryInsertFailsFastOnSaturatedPool(t *testing.T) {
	r, d := noteRepo(t)
	d.cfg.AcquireTimeout = 80 * time.Millisecond
	release := saturate(t, d)
	defer release()
	n := Note{Title: "x"}
	if err := r.Insert(context.Background(), &n); !errors.Is(err, ErrPoolTimeout) {
		t.Fatalf("want ErrPoolTimeout, got %v", err)
	}
}

func TestQueryRowFailsFastOnSaturatedPool(t *testing.T) {
	d := kv(t)
	d.cfg.AcquireTimeout = 80 * time.Millisecond
	release := saturate(t, d)
	defer release()
	row := d.QueryRow(context.Background(), "SELECT 1")
	var one int
	if err := row.Scan(&one); !errors.Is(err, ErrPoolTimeout) {
		t.Fatalf("Scan: want ErrPoolTimeout, got %v", err)
	}
	if !errors.Is(row.Err(), ErrPoolTimeout) {
		t.Fatalf("Err: want ErrPoolTimeout, got %v", row.Err())
	}
	release()
	if err := d.QueryRow(context.Background(), "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("a free pool must work: %v %d", err, one)
	}
	if err := d.QueryRow(context.Background(), "SELECT 1 WHERE 0").Scan(&one); !IsNotFound(err) {
		t.Fatalf("no rows must still be sql.ErrNoRows: %v", err)
	}
}
