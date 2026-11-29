package outbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/tracetest"

	_ "modernc.org/sqlite"
)

var (
	quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx   = context.Background()
)

type Created struct {
	ID   int    `json:"id"`
	Note string `json:"note"`
}

var Orders = messaging.NewTopic[Created]("orders.created")

func testCfg() Config {
	return Config{Relay: true, PollInterval: 10 * time.Millisecond, BatchSize: 100, LeaseTTL: time.Second,
		Retention: time.Hour, InboxRetention: time.Hour, RequireTransaction: true, AutoMigrate: true}
}

func newDB(t *testing.T) *db.DB {
	t.Helper()
	if dsn := os.Getenv("GRAFT_OUTBOX_MYSQL_DSN"); dsn != "" {
		return mysqlDB(t, dsn) // the same tests against a real MySQL (make integration)
	}
	path := filepath.Join(t.TempDir(), "outbox.db")
	d, err := db.New(db.Config{Driver: "sqlite", DSN: "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		MaxOpenConns: 8, MaxIdleConns: 8, PingTimeout: time.Second, Migrate: "off", ConnMaxLifetime: time.Hour, ConnMaxIdleTime: time.Hour},
		quiet, "test", db.MigrationSet{})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(ctx) })
	if _, err := d.Exec(ctx, "CREATE TABLE orders (id INTEGER PRIMARY KEY, note TEXT)"); err != nil {
		t.Fatal(err)
	}
	return d
}

type rig struct {
	d      *db.DB
	o      *Outbox
	broker *messaging.Memory
}

func newRig(t *testing.T, mod func(*Config)) *rig {
	t.Helper()
	cfg := testCfg()
	if mod != nil {
		mod(&cfg)
	}
	d := newDB(t)
	o, err := New(d, cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return &rig{d, o, messaging.NewMemory(4)}
}

func (r *rig) relay(t *testing.T) *Relay {
	t.Helper()
	rel := NewRelay(r.o, r.o.cfg, r.broker, quiet)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = rel.Run(rctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return rel
}

// save writes a business row and its event in one transaction.
func (r *rig) save(c context.Context, id int, note string, opts ...messaging.PublishOption) error {
	return r.d.Tx(c, func(c context.Context) error {
		if _, err := r.d.Exec(c, "INSERT INTO orders (id, note) VALUES (?, ?)", id, note); err != nil {
			return err
		}
		return Publish(c, r.o, Orders, Created{ID: id, Note: note}, opts...)
	})
}

type received struct {
	mu   sync.Mutex
	msgs []messaging.Message
}

func (r *received) add(m messaging.Message) { r.mu.Lock(); r.msgs = append(r.msgs, m); r.mu.Unlock() }
func (r *received) count() int              { r.mu.Lock(); defer r.mu.Unlock(); return len(r.msgs) }

func (r *rig) listen(t *testing.T, group string) *received {
	t.Helper()
	got := &received{}
	sub, err := r.broker.Subscribe(ctx, messaging.SubscribeSpec{Topic: "orders.created", Group: group, MaxInFlight: 4},
		func(_ context.Context, d messaging.Delivery) { got.add(d.Message); _ = d.Ack() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cx, c := context.WithTimeout(ctx, time.Second); defer c(); _ = sub.Close(cx) })
	return got
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func countRows(t *testing.T, d *db.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ---- the outbox pattern

func TestCommittedEventIsRelayedWithItsEnvelope(t *testing.T) {
	r := newRig(t, nil)
	got := r.listen(t, "g")
	r.relay(t)
	pctx := graft.WithTenant(graft.WithRequestID(ctx, "req-9"), "acme")
	if err := r.save(pctx, 1, "first", messaging.Key("order-1")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the relayed message", func() bool { return got.count() == 1 })
	m := got.msgs[0]
	if m.Topic != "orders.created" || m.Key != "order-1" || !strings.Contains(string(m.Body), `"id":1`) {
		t.Fatalf("%+v", m)
	}
	h := m.Headers
	if h[messaging.HeaderRequestID] != "req-9" || h[messaging.HeaderTenant] != "acme" || h[messaging.HeaderID] == "" || h[messaging.HeaderContentType] != "application/json" {
		t.Fatalf("the envelope captured at write time survives the relay: %v", h)
	}
	eventually(t, "the row to be marked published", func() bool {
		return countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox WHERE published_at IS NOT NULL") == 1
	})
}

func TestRolledBackTransactionPublishesNothing(t *testing.T) {
	r := newRig(t, nil)
	got := r.listen(t, "g")
	r.relay(t)
	err := r.d.Tx(ctx, func(c context.Context) error {
		_, _ = r.d.Exec(c, "INSERT INTO orders (id, note) VALUES (1, 'x')")
		if err := Publish(c, r.o, Orders, Created{ID: 1}); err != nil {
			return err
		}
		return errors.New("business rule failed")
	})
	if err == nil {
		t.Fatal("want the failure")
	}
	time.Sleep(150 * time.Millisecond)
	if got.count() != 0 || countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox") != 0 || countRows(t, r.d, "SELECT COUNT(*) FROM orders") != 0 {
		t.Fatal("the event exists if and only if the data does")
	}
}

func TestPublishOutsideATransactionIsRefusedByDefault(t *testing.T) {
	r := newRig(t, nil)
	err := Publish(ctx, r.o, Orders, Created{ID: 1})
	if !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("%v", err)
	}
	r2 := newRig(t, func(c *Config) { c.RequireTransaction = false })
	if err := Publish(ctx, r2.o, Orders, Created{ID: 1}); err != nil {
		t.Fatalf("require_transaction: false allows it: %v", err)
	}
}

func TestSameIDStoresOnce(t *testing.T) {
	r := newRig(t, nil)
	for range 3 {
		if err := r.d.Tx(ctx, func(c context.Context) error {
			return Publish(c, r.o, Orders, Created{ID: 1}, messaging.WithID("evt-1"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox"); n != 1 {
		t.Fatalf("a repeated id (e.g. a retried request) must not create duplicate events: %d", n)
	}
}

func TestOrderIsPreservedAcrossBatches(t *testing.T) {
	r := newRig(t, func(c *Config) { c.BatchSize = 7 })
	got := r.listen(t, "g")
	const n = 50
	for i := range n {
		if err := r.save(ctx, i, strconv.Itoa(i), messaging.Key("same")); err != nil {
			t.Fatal(err)
		}
	}
	r.relay(t)
	eventually(t, "all messages", func() bool { return got.count() == n })
	for i, m := range got.msgs {
		if !strings.Contains(string(m.Body), fmt.Sprintf(`"id":%d,`, i)) {
			t.Fatalf("message %d out of order: %s", i, m.Body)
		}
	}
}

// ---- failure handling

type flakyBroker struct {
	*messaging.Memory
	down atomic.Bool
}

func (f *flakyBroker) Publish(c context.Context, msgs ...messaging.Message) error {
	if f.down.Load() {
		return errors.New("broker unavailable")
	}
	return f.Memory.Publish(c, msgs...)
}

func TestBrokerOutageLosesNothingAndKeepsOrder(t *testing.T) {
	r := newRig(t, nil)
	fb := &flakyBroker{Memory: r.broker}
	fb.down.Store(true)
	rel := NewRelay(r.o, r.o.cfg, fb, quiet)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = rel.Run(rctx); close(done) }()
	defer func() { cancel(); <-done }()

	got := r.listen(t, "g")
	for i := range 5 {
		if err := r.save(ctx, i, "x", messaging.Key("k")); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if got.count() != 0 || countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox WHERE published_at IS NULL") != 5 {
		t.Fatal("while the broker is down every message waits in the outbox")
	}
	if n := countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox WHERE last_error IS NOT NULL"); n == 0 {
		t.Fatal("the failure is recorded")
	}
	if n := countRows(t, r.d, "SELECT MAX(attempts) FROM graft_outbox"); n != 0 {
		t.Fatalf("an outage is not the messages' fault: no attempt may be charged (or they would be parked): %d", n)
	}
	fb.down.Store(false)
	eventually(t, "recovery", func() bool { return got.count() == 5 })
	for i, m := range got.msgs {
		if !strings.Contains(string(m.Body), fmt.Sprintf(`"id":%d,`, i)) {
			t.Fatalf("order must survive an outage: %s", m.Body)
		}
	}
}

func TestCrashAfterPublishingSendsAgainWithTheSameID(t *testing.T) {
	r := newRig(t, nil)
	got := r.listen(t, "g")
	rel := NewRelay(r.o, r.o.cfg, r.broker, quiet)
	var crashed atomic.Bool
	rel.afterPublish = func() error {
		if crashed.CompareAndSwap(false, true) {
			return errors.New("simulated crash between publish and mark")
		}
		return nil
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = rel.Run(rctx); close(done) }()
	defer func() { cancel(); <-done }()

	if err := r.save(ctx, 1, "x"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the duplicate", func() bool { return got.count() == 2 })
	if got.msgs[0].Headers[messaging.HeaderID] != got.msgs[1].Headers[messaging.HeaderID] {
		t.Fatal("a re-publish after a crash must carry the same message id, so consumers can deduplicate")
	}
}

// ---- inbox: exactly-once effects on top of at-least-once delivery

func TestInboxTurnsDuplicatesIntoOneEffect(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.d.Exec(ctx, "CREATE TABLE invoices (order_id INTEGER, n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	inbox := NewInbox(r.o)
	mc := messaging.NewConsumers(r.broker, messaging.Config{Concurrency: 4, MaxAttempts: 3, BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond}, quiet, messaging.NewMetrics())
	var runs atomic.Int32
	messaging.Subscribe(mc, Orders, "billing", Idempotent(inbox, "billing", func(c context.Context, o Created) error {
		runs.Add(1)
		_, err := r.d.Exec(c, "INSERT INTO invoices (order_id, n) VALUES (?, 1)", o.ID)
		return err
	}))
	if err := mc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cx, c := context.WithTimeout(ctx, time.Second); defer c(); _ = mc.Stop(cx) }()

	// The same event is delivered three times: the relay re-sent it after a crash.
	msg, _ := Orders.Message(ctx, Created{ID: 7}, messaging.WithID("evt-7"))
	for range 3 {
		if err := r.broker.Publish(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "all deliveries handled", func() bool { return r.broker.Pending("orders.created", "billing") == 0 })
	if n := countRows(t, r.d, "SELECT COUNT(*) FROM invoices"); n != 1 || runs.Load() != 1 {
		t.Fatalf("three deliveries, one effect: invoices=%d handler runs=%d", n, runs.Load())
	}
}

func TestInboxRollsBackWithAFailingHandler(t *testing.T) {
	r := newRig(t, nil)
	inbox := NewInbox(r.o)
	if _, err := r.d.Exec(ctx, "CREATE TABLE effects (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	mctx := func() context.Context {
		return messaging.WithMetaForTest(ctx, messaging.Meta{ID: "m-1"})
	}
	boom := errors.New("handler failed")
	err := inbox.Once(mctx(), "c", func(c context.Context) error {
		_, _ = r.d.Exec(c, "INSERT INTO effects VALUES (1)")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("%v", err)
	}
	if countRows(t, r.d, "SELECT COUNT(*) FROM graft_inbox") != 0 || countRows(t, r.d, "SELECT COUNT(*) FROM effects") != 0 {
		t.Fatal("a failed handler must leave neither its writes nor its inbox row, so the retry starts clean")
	}
	if err := inbox.Once(mctx(), "c", func(c context.Context) error {
		_, err := r.d.Exec(c, "INSERT INTO effects VALUES (1)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ran := false
	_ = inbox.Once(mctx(), "c", func(context.Context) error { ran = true; return nil })
	if ran || countRows(t, r.d, "SELECT COUNT(*) FROM effects") != 1 {
		t.Fatal("the retry succeeded once and the next duplicate was skipped")
	}
	// another consumer of the same message is independent
	other := false
	_ = inbox.Once(mctx(), "other-consumer", func(context.Context) error { other = true; return nil })
	if !other {
		t.Fatal("deduplication is per consumer: a different consumer must still process the message")
	}
	if err := inbox.Once(ctx, "c", func(context.Context) error { return nil }); err == nil {
		t.Fatal("Once outside a message context is a programming error")
	}
}

// ---- leader election

func TestOnlyOneRelayIsActiveAndAnotherTakesOver(t *testing.T) {
	r := newRig(t, func(c *Config) { c.LeaseTTL = time.Second })
	got := r.listen(t, "g")
	mk := func() (*Relay, context.CancelFunc, chan struct{}) {
		rel := NewRelay(r.o, r.o.cfg, r.broker, quiet)
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = rel.Run(rctx); close(done) }()
		return rel, cancel, done
	}
	a, cancelA, doneA := mk()
	eventually(t, "A to lead", func() bool { return a.IsLeader() })
	b, cancelB, doneB := mk()
	defer func() { cancelB(); <-doneB }()
	time.Sleep(150 * time.Millisecond)
	if b.IsLeader() {
		t.Fatal("two relays must never be active at once")
	}
	for i := range 3 {
		_ = r.save(ctx, i, "x")
	}
	eventually(t, "A to relay", func() bool { return got.count() == 3 })
	if b.published.Load() != 0 {
		t.Fatal("the standby must not publish")
	}

	cancelA() // A stops and releases its lease
	<-doneA
	eventually(t, "B to take over", func() bool { return b.IsLeader() })
	_ = r.save(ctx, 10, "after failover")
	eventually(t, "B to relay after failover", func() bool { return got.count() == 4 })
}

func TestExpiredLeaseOfACrashedRelayIsTakenOver(t *testing.T) {
	r := newRig(t, func(c *Config) { c.LeaseTTL = time.Second })
	// A relay "crashed" holding the lease: nobody released it, it just expires.
	_, err := r.d.Exec(ctx, "INSERT INTO graft_leases (name, holder, expires_at) VALUES ('outbox-relay', 'dead-instance', ?)", time.Now().UTC().Add(400*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	rel := r.relay(t)
	time.Sleep(150 * time.Millisecond)
	if rel.IsLeader() {
		t.Fatal("must wait for the dead holder's lease to expire")
	}
	eventually(t, "takeover after expiry", func() bool { return rel.IsLeader() })
}

func TestLeaseSemantics(t *testing.T) {
	r := newRig(t, nil)
	a := &lease{o: r.o, name: "x", holder: "a", ttl: time.Second}
	b := &lease{o: r.o, name: "x", holder: "b", ttl: time.Second}
	if ok, _ := a.acquire(ctx); !ok {
		t.Fatal("free lease")
	}
	if ok, _ := b.acquire(ctx); ok {
		t.Fatal("held by a")
	}
	if ok, _ := a.acquire(ctx); !ok {
		t.Fatal("the holder renews")
	}
	_ = a.release(ctx)
	if ok, _ := b.acquire(ctx); !ok {
		t.Fatal("free after release")
	}
	if err := a.release(ctx); err != nil { // releasing someone else's lease is a no-op
		t.Fatal(err)
	}
	if ok, _ := a.acquire(ctx); ok {
		t.Fatal("a must not steal b's lease by releasing it")
	}
}

func TestCleanupAndMetrics(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Retention = time.Minute; c.InboxRetention = time.Minute })
	old := time.Now().UTC().Add(-time.Hour)
	_, _ = r.d.Exec(ctx, "INSERT INTO graft_outbox (id, topic, msg_key, headers, body, created_at, published_at, attempts) VALUES ('old','t','','{}','',?,?,0)", old, old)
	_, _ = r.d.Exec(ctx, "INSERT INTO graft_inbox (consumer, message_id, processed_at) VALUES ('c','old',?)", old)
	got := r.listen(t, "g")
	rel := r.relay(t)
	_ = r.save(ctx, 1, "x")
	eventually(t, "relay + cleanup", func() bool {
		return got.count() == 1 && countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox WHERE id = 'old'") == 0 &&
			countRows(t, r.d, "SELECT COUNT(*) FROM graft_inbox") == 0
	})
	m := map[string]float64{}
	for _, s := range rel.Metrics() {
		m[s.Name] = s.Value
	}
	if m["outbox_published_total"] != 1 || m["outbox_relay_active"] != 1 {
		t.Fatalf("%v", m)
	}
	if _, ok := m["outbox_pending"]; !ok {
		t.Fatalf("pending gauge missing: %v", m)
	}
}

func TestUnsupportedDialectIsRejected(t *testing.T) {
	for _, ok := range []string{"postgres", "sqlite", "mysql"} {
		if err := checkDialect(ok); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	if err := checkDialect("sqlserver"); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("a dialect whose SQL the outbox does not speak is refused: %v", err)
	}
}

// ---- wired through the framework

func TestModuleEndToEnd(t *testing.T) {
	path := t.TempDir() + "/app.db"
	cfg := config.FromMap(map[string]any{
		"database":  map[string]any{"driver": "sqlite", "dsn": "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", "max_open_conns": 8, "max_idle_conns": 8},
		"outbox":    map[string]any{"poll_interval": "10ms"},
		"messaging": map[string]any{"backoff_base": "1ms"},
	})
	got := make(chan Created, 1)
	var d *db.DB
	var ob *Outbox
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), graft.Profile("dev"),
		db.Module(), messaging.Module(), Module(),
		graft.NewModule("app", graft.Invoke(func(c *messaging.Consumers, in *Inbox, database *db.DB, o *Outbox) {
			d, ob = database, o
			messaging.Subscribe(c, Orders, "search", Idempotent(in, "search", func(_ context.Context, v Created) error { got <- v; return nil }))
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Tx(ctx, func(c context.Context) error { return Publish(c, ob, Orders, Created{ID: 99, Note: "e2e"}) }); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-got:
		if v.ID != 99 {
			t.Fatalf("%+v", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write -> outbox -> relay -> broker -> consumer did not complete")
	}
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := app.Stop(sctx); err != nil {
		t.Fatal(err)
	}
}

// ---- tracing

func TestTraceSurvivesTheOutboxRelayAndBroker(t *testing.T) {
	rec := tracetest.Install(t)
	r := newRig(t, nil)
	mc := messaging.NewConsumers(r.broker, messaging.Config{Concurrency: 2, MaxAttempts: 2, BackoffBase: time.Millisecond, BackoffMax: time.Millisecond}, quiet, messaging.NewMetrics())
	done := make(chan struct{}, 1)
	messaging.Subscribe(mc, Orders, "g", func(context.Context, Created) error { done <- struct{}{}; return nil })
	if err := mc.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cx, c := context.WithTimeout(ctx, time.Second); defer c(); _ = mc.Stop(cx) }()
	r.relay(t)

	rctx, request := graft.StartSpan(ctx, graft.SpanServer, "POST /orders")
	if err := r.save(rctx, 1, "x"); err != nil {
		t.Fatal(err)
	}
	request.End(nil)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no delivery")
	}
	req, _ := rec.Find("POST /orders")
	consume, ok := rec.Find("process orders.created")
	if !ok {
		t.Fatalf("%+v", rec.Spans())
	}
	if consume.TraceID != req.TraceID {
		t.Fatalf("the trace must run from the request, through the database row, the relay and the broker, to the consumer: request %s, consumer %s", req.TraceID, consume.TraceID)
	}
}

func TestRelayPublishesToTheConfiguredBroker(t *testing.T) {
	for _, tc := range []struct {
		broker  string
		wantDef bool
	}{{"", true}, {"default", true}, {"events", false}} {
		t.Run("broker="+tc.broker, func(t *testing.T) {
			named := messaging.NewMemory(1)
			cfg := config.FromMap(map[string]any{
				"database": map[string]any{"driver": "sqlite", "dsn": "file:" + filepath.Join(t.TempDir(), "o.db"), "max_open_conns": 4, "max_idle_conns": 4},
				"outbox":   map[string]any{"broker": tc.broker, "relay": false},
			})
			var rel *Relay
			var def messaging.Broker
			app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg),
				db.Module(), messaging.Module(messaging.WithNamedBroker("events", named)), Module(),
				graft.NewModule("t", graft.Invoke(func(r *Relay, b messaging.Broker) { rel, def = r, b })))
			if err != nil {
				t.Fatal(err)
			}
			if err := app.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer app.Stop(ctx)
			if got := rel.pub == def; got != tc.wantDef {
				t.Fatalf("relay publishes to default=%v, want %v", got, tc.wantDef)
			}
			if !tc.wantDef && rel.pub != messaging.Broker(named) {
				t.Fatal("the relay must publish to the named broker")
			}
		})
	}
	if _, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(config.FromMap(map[string]any{
		"database": map[string]any{"driver": "sqlite", "dsn": "file:x?mode=memory", "max_open_conns": 2},
		"outbox":   map[string]any{"broker": "nowhere"}})),
		db.Module(), messaging.Module(), Module()); err == nil || !strings.Contains(err.Error(), "outbox.broker") {
		t.Fatalf("an unknown outbox.broker must fail startup naming the setting: %v", err)
	}
}

// poisonBroker refuses any message whose body mentions "poison".
type poisonBroker struct{ *messaging.Memory }

func (p poisonBroker) Publish(c context.Context, msgs ...messaging.Message) error {
	for _, m := range msgs {
		if strings.Contains(string(m.Body), "poison") {
			return errors.New("message too large")
		}
	}
	return p.Memory.Publish(c, msgs...)
}

// One message the broker always refuses must not hold back the others for
// ever: it is charged its own failures, parked after MaxAttempts and kept for
// inspection, while the rest go out in order.
func TestAPoisonMessageIsParkedAndTheRestFlow(t *testing.T) {
	r := newRig(t, func(c *Config) { c.MaxAttempts = 3 })
	rel := NewRelay(r.o, r.o.cfg, poisonBroker{r.broker}, quiet)
	got := r.listen(t, "g")
	for i, note := range []string{"a", "b", "poison", "c", "d"} {
		key := "k1"
		if i >= 3 {
			key = "k2"
		}
		if err := r.save(ctx, i, note, messaging.Key(key)); err != nil {
			t.Fatal(err)
		}
	}
	for range 6 {
		_, _ = rel.cycle(ctx)
	}
	eventually(t, "the healthy messages to arrive", func() bool { return got.count() == 4 })
	if n := countRows(t, r.d, "SELECT COUNT(*) FROM graft_outbox WHERE published_at IS NULL"); n != 1 {
		t.Fatalf("only the poison message stays unpublished: %d", n)
	}
	if n, _ := r.o.Parked(ctx); n != 1 {
		t.Fatalf("the poison message is parked: %d", n)
	}
	if n, _, _ := r.o.Pending(ctx); n != 0 {
		t.Fatalf("a parked message is not pending (the lag metric must not grow for ever): %d", n)
	}
	got.mu.Lock()
	defer got.mu.Unlock()
	var order []string
	for _, m := range got.msgs {
		for _, n := range []string{"a", "b", "c", "d"} {
			if strings.Contains(string(m.Body), `"note":"`+n+`"`) {
				order = append(order, n)
			}
		}
	}
	if strings.Join(order, "") != "abcd" {
		t.Fatalf("the healthy messages keep their order: %v", order)
	}
}

// A row whose stored form cannot be decoded is parked at once.
func TestAnUndecodableRowIsParkedAtOnce(t *testing.T) {
	r := newRig(t, func(c *Config) { c.MaxAttempts = 5 })
	rel := NewRelay(r.o, r.o.cfg, r.broker, quiet)
	if err := r.save(ctx, 1, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(ctx, "UPDATE graft_outbox SET headers = 'not json'"); err != nil {
		t.Fatal(err)
	}
	if err := r.save(ctx, 2, "y"); err != nil {
		t.Fatal(err)
	}
	got := r.listen(t, "g")
	_, _ = rel.cycle(ctx)
	eventually(t, "the good message", func() bool { return got.count() == 1 })
	if n, _ := r.o.Parked(ctx); n != 1 {
		t.Fatalf("parked: %d", n)
	}
}
