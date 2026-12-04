package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/jobs"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/outbox"
)

// chaosDB opens a database of engine e through a fresh Toxiproxy proxy.
func chaosDB(t *testing.T, e engine, dsn string, set db.MigrationSet) (*db.DB, *toxiproxy) {
	t.Helper()
	p := chaosProxy(t, upstreamOf(t, dsn))
	return e.open(t, p.via(dsn), set, func(c *db.Config) { c.MaxOpenConns, c.MaxIdleConns = 4, 4 }), p
}

// A stalled database: every query with a deadline returns by it, readiness
// reports the fault within its own timeout, the stuck connections do not
// poison the pool, and queries work again once the stall ends.
func TestChaosDatabaseStall(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, p := chaosDB(t, e, dsn, db.MigrationSet{})
		tbl := e.table(t, d, "CREATE TABLE {t} (id INT PRIMARY KEY)")
		var n int
		if err := d.QueryRow(context.Background(), "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil {
			t.Fatal(err)
		}

		heal := p.stall()
		defer heal()
		var wg sync.WaitGroup
		var failed atomic.Int32
		took := within(t, "8 queries with a 1s deadline", 10*time.Second, func() {
			for range 8 { // twice the pool: half wait for a connection
				wg.Add(1)
				go func() {
					defer wg.Done()
					ctx, cancel := ctxFor(time.Second)
					defer cancel()
					var n int
					if d.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n) != nil {
						failed.Add(1)
					}
				}()
			}
			wg.Wait()
		})
		if failed.Load() != 8 {
			t.Fatalf("%d of 8 queries failed on a stalled database", failed.Load())
		}
		t.Logf("8 queries on a stalled %s gave up in %v", e.name, took.Round(time.Millisecond))
		within(t, "readiness", 10*time.Second, func() {
			ctx, cancel := ctxFor(2 * time.Second)
			defer cancel()
			if d.HealthCheck(ctx) == nil {
				t.Error("readiness must report a stalled database")
			}
		})

		heal()
		eventually(t, "queries succeed after the stall", 30*time.Second, func() bool {
			ctx, cancel := ctxFor(2 * time.Second)
			defer cancel()
			return d.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n) == nil
		})
		within(t, "a full pool's worth of queries after the stall", 15*time.Second, func() {
			for range 16 {
				ctx, cancel := ctxFor(2 * time.Second)
				err := d.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n)
				cancel()
				if err != nil {
					t.Errorf("after the stall: %v", err)
					return
				}
			}
		})
	})
}

// A slow database: a deadline shorter than the round trip fails fast, a
// longer one succeeds, and a transaction commits correctly.
func TestChaosDatabaseLatency(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, p := chaosDB(t, e, dsn, db.MigrationSet{})
		tbl := e.table(t, d, "CREATE TABLE {t} (id INT PRIMARY KEY)")
		heal := p.latency(300 * time.Millisecond)
		defer heal()
		var n int
		took := within(t, "a query with a 100ms deadline", 5*time.Second, func() {
			ctx, cancel := ctxFor(100 * time.Millisecond)
			defer cancel()
			if d.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n) == nil {
				t.Error("a 100ms deadline cannot be met at 300ms per round trip")
			}
		})
		if took > 2*time.Second {
			t.Errorf("the deadline was not honoured: %v", took)
		}
		ctx, cancel := ctxFor(20 * time.Second)
		defer cancel()
		if err := d.Tx(ctx, func(ctx context.Context) error {
			for i := 1; i <= 3; i++ {
				if _, err := d.Exec(ctx, "INSERT INTO "+tbl+" (id) VALUES ("+strconv.Itoa(i)+")"); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("a slow transaction must still commit: %v", err)
		}
		heal()
		if err := d.QueryRow(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil || n != 3 {
			t.Fatalf("rows after the slow transaction: %d %v", n, err)
		}
	})
}

// Connections reset in the middle of a transaction: it fails, nothing of it
// is committed, and the pool replaces the broken connections.
func TestChaosDatabaseResetMidTransaction(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, p := chaosDB(t, e, dsn, db.MigrationSet{})
		tbl := e.table(t, d, "CREATE TABLE {t} (id INT PRIMARY KEY)")
		ctx, cancel := ctxFor(30 * time.Second)
		defer cancel()
		var heal func()
		err := d.Tx(ctx, func(ctx context.Context) error {
			if _, err := d.Exec(ctx, "INSERT INTO "+tbl+" (id) VALUES (1)"); err != nil {
				return err
			}
			heal = p.reset()
			_, err := d.Exec(ctx, "INSERT INTO "+tbl+" (id) VALUES (2)")
			return err
		})
		if heal != nil {
			defer heal()
		}
		if err == nil {
			t.Fatal("a transaction whose connection was reset must fail")
		}
		heal()
		var n int
		eventually(t, "the pool recovers after the resets", 30*time.Second, func() bool {
			qctx, qc := ctxFor(2 * time.Second)
			defer qc()
			return d.QueryRow(qctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n) == nil
		})
		if n != 0 {
			t.Fatalf("%d row(s) of the failed transaction were committed", n)
		}
	})
}

// The jobs worker through a long database stall. A poll in flight when the
// stall starts must give up by itself (a reply lost with a dead host would
// otherwise be waited for until TCP gives up, about 15 minutes), so the
// worker reports the fault while it lasts, and works again after it.
func TestChaosJobsSurviveDatabaseStall(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, p := chaosDB(t, e, e.isolated(t, dsn), db.MigrationSet{})
		q, err := jobs.NewQueue(d, jobCfg(), quiet)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		done := map[int]bool{}
		rec := &logRecorder{}
		w := jobs.NewWorker(q, jobCfg(), slog.New(rec), jobs.NewMetrics())
		runWorkerWith(t, w, func(w *jobs.Worker) {
			greet.Handle(w, func(_ context.Context, id int) error {
				mu.Lock()
				done[id] = true
				mu.Unlock()
				return nil
			})
		})
		count := func() int { mu.Lock(); defer mu.Unlock(); return len(done) }
		enqueue := func(from, to int) {
			for i := from; i <= to; i++ {
				ctx, cancel := ctxFor(10 * time.Second)
				if _, err := greet.Enqueue(ctx, q, i); err != nil {
					t.Fatalf("enqueue %d: %v", i, err)
				}
				cancel()
			}
		}
		enqueue(1, 20)
		eventually(t, "the first 20 jobs run", 30*time.Second, func() bool { return count() == 20 })

		heal := p.stall()
		defer heal()
		start := time.Now()
		// jobCfg's visibility timeout is 10s: a poll is given at most that long.
		eventually(t, "the worker keeps reporting the stalled database", 30*time.Second, func() bool { return rec.count("claiming jobs failed") >= 2 })
		t.Logf("the worker reported the stall after %v", time.Since(start).Round(100*time.Millisecond))
		heal()
		enqueue(21, 40)
		eventually(t, "jobs enqueued after the stall run", 60*time.Second, func() bool { return count() == 40 })
	})
}

// The outbox relay through a long database stall: a step in flight gives up
// within the lease TTL (past it another instance may take over anyway), the
// relay reports the fault, and it publishes again after the stall.
func TestChaosOutboxRelaySurvivesDatabaseStall(t *testing.T) {
	forEachEngine(t, func(t *testing.T, e engine, dsn string) {
		d, p := chaosDB(t, e, e.isolated(t, dsn), db.MigrationSet{})
		cfg := outbox.Config{Relay: true, PollInterval: 50 * time.Millisecond, BatchSize: 100, LeaseTTL: 2 * time.Second,
			Retention: time.Hour, InboxRetention: time.Hour, AutoMigrate: true, Broker: "default", MaxAttempts: 5}
		o, err := outbox.New(d, cfg, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		broker := messaging.NewMemory(1)
		topic := messaging.NewTopic[orderCreated]("it.chaos.orders")
		var mu sync.Mutex
		seen := map[int]bool{}
		sub, err := broker.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: topic.Name(), Group: "g"},
			func(_ context.Context, dl messaging.Delivery) {
				var v orderCreated
				_ = json.Unmarshal(dl.Message.Body, &v)
				mu.Lock()
				seen[v.ID] = true
				mu.Unlock()
				_ = dl.Ack()
			})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close(context.Background())
		rec := &logRecorder{}
		relay := outbox.NewRelay(o, cfg, broker, slog.New(rec))
		rctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { _ = relay.Run(rctx); close(stopped) }()
		defer func() { cancel(); <-stopped }()

		got := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }
		save := func(from, to int) {
			for i := from; i <= to; i++ {
				ctx, cc := ctxFor(10 * time.Second)
				if err := d.Tx(ctx, func(ctx context.Context) error { return outbox.Publish(ctx, o, topic, orderCreated{ID: i}) }); err != nil {
					t.Fatalf("save %d: %v", i, err)
				}
				cc()
			}
		}
		save(1, 20)
		eventually(t, "the first 20 events", 30*time.Second, func() bool { return got() == 20 })
		heal := p.stall()
		defer heal()
		start := time.Now()
		// A live loop goes on reporting while the stall lasts; one stuck in a call reports once at most.
		eventually(t, "the relay keeps reporting the stalled database", 15*time.Second, func() bool { return rec.count("ERROR") >= 3 })
		t.Logf("the relay reported the stall after %v", time.Since(start).Round(100*time.Millisecond))
		heal()
		save(21, 40)
		eventually(t, "events saved after the stall are published", 60*time.Second, func() bool { return got() == 40 })
	})
}
