package integration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/cache"
	gredis "github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/httpclient"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
	gnats "github.com/Octophyn/graft/messaging/nats"
	"github.com/Octophyn/graft/outbox"
)

// A stalled Redis under a fail_open cache: every request is still answered
// (by the loader), each within the store's timeouts until the breaker skips
// Redis, then at once; readiness reports it; caching resumes after the stall.
func TestChaosRedisStall(t *testing.T) {
	p := chaosProxy(t, need(t, "GRAFT_IT_REDIS_ADDR"))
	s, err := gredis.New(gredis.Options{Addrs: []string{p.Addr}, KeyPrefix: uniq(t),
		DialTimeout: 300 * time.Millisecond, ReadTimeout: 300 * time.Millisecond, WriteTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	raw := config.FromMap(map[string]any{"cache": map[string]any{"driver": "redis", "breaker_failures": 3, "breaker_cooldown": "500ms"}})
	cc, err := config.Bind[cache.Config](raw, "cache")
	if err != nil {
		t.Fatal(err)
	}
	var set cache.Drivers
	cache.WithInstance("default", gredis.Backend(s))(&set)
	m, err := cache.NewManager(cc, raw, cache.NewRegistry(cc), quiet, set)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cache.Typed[string, string](m, "chaos")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	load := func(context.Context) (string, error) { return "loaded", nil }
	if _, err := c.GetOrLoad(ctx, "warm", load); err != nil {
		t.Fatal(err)
	}

	heal := p.stall()
	defer heal()
	took := within(t, "50 requests with Redis stalled", 15*time.Second, func() {
		for i := range 50 {
			if v, err := c.GetOrLoad(ctx, "k"+strconv.Itoa(i), load); err != nil || v != "loaded" {
				t.Errorf("fail_open must answer every request: %q %v", v, err)
				return
			}
		}
	})
	t.Logf("50 requests with Redis stalled took %v", took.Round(time.Millisecond))
	if took > 5*time.Second {
		t.Fatalf("requests waited on the stalled Redis instead of being skipped: %v", took)
	}
	within(t, "readiness", 5*time.Second, func() {
		hctx, cancel := ctxFor(time.Second)
		defer cancel()
		if m.HealthCheck(hctx) == nil {
			t.Error("readiness must report a stalled Redis")
		}
	})

	heal()
	eventually(t, "caching resumes after the stall", 20*time.Second, func() bool {
		_ = c.Set(ctx, "back", "yes")
		v, ok, err := c.Get(ctx, "back")
		return err == nil && ok && v == "yes"
	})
}

// A stalled NATS server: a publish with a deadline returns by it, the client
// notices the dead connection by its pings (within ping_interval x
// max_pings_out), readiness reports it, and once the stall ends the client
// reconnects and every acknowledged message is consumed.
func TestChaosNATSStall(t *testing.T) {
	p := chaosProxy(t, upstreamOf(t, need(t, "GRAFT_IT_NATS_URL")))
	b, err := gnats.New(gnats.Options{URL: "nats://" + p.Addr, Partitions: 2, AckWait: 2 * time.Second,
		PingInterval: time.Second, MaxPingsOut: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := ctxFor(5 * time.Second)
		defer cancel()
		_ = b.Close(ctx)
	})
	ctx := context.Background()
	topic := messagingtest.Topic(t)
	var mu sync.Mutex
	got := map[int]bool{}
	sub, err := b.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic, Group: "chaos", StartAt: messaging.Earliest},
		func(_ context.Context, d messaging.Delivery) {
			n, _ := strconv.Atoi(string(d.Message.Body))
			mu.Lock()
			got[n] = true
			mu.Unlock()
			_ = d.Ack()
		})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := ctxFor(5 * time.Second)
		defer cancel()
		_ = sub.Close(cctx)
	}()
	acked := map[int]bool{}
	publish := func(n int, d time.Duration) error {
		pctx, cancel := ctxFor(d)
		defer cancel()
		err := b.Publish(pctx, messaging.Message{Topic: topic, Key: strconv.Itoa(n % 4), Body: []byte(strconv.Itoa(n))})
		if err == nil {
			acked[n] = true
		}
		return err
	}
	for i := range 20 {
		if err := publish(i, 5*time.Second); err != nil {
			t.Fatal(err)
		}
	}

	heal := p.stall()
	defer heal()
	took := within(t, "a publish with a 1s deadline", 10*time.Second, func() {
		if publish(1000, time.Second) == nil {
			t.Error("a publish cannot be acknowledged by a stalled server")
		}
	})
	t.Logf("publish on a stalled NATS gave up after %v", took.Round(time.Millisecond))
	eventually(t, "the client notices the dead connection", 15*time.Second, func() bool {
		hctx, cancel := ctxFor(time.Second)
		defer cancel()
		return b.HealthCheck(hctx) != nil
	})

	heal()
	eventually(t, "publishing works again", 60*time.Second, func() bool { return publish(2000, 2*time.Second) == nil })
	for i := 20; i < 40; i++ {
		if err := publish(i, 5*time.Second); err != nil {
			t.Fatalf("after the stall: %v", err)
		}
	}
	eventually(t, "every acknowledged message is consumed", 60*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for n := range acked {
			if !got[n] {
				return false
			}
		}
		return true
	})
}

// An outbound HTTP dependency that stalls: each attempt is cut at
// attempt_timeout, the call fails by its overall timeout, the circuit opens so
// further calls fail at once without waiting, and after the cooldown a probe
// finds the dependency back.
func TestChaosHTTPClientStall(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	p := chaosProxy(t, upstreamOf(t, srv.URL))
	c, err := httpclient.New("chaos", httpclient.Config{Timeout: 3 * time.Second, AttemptTimeout: 300 * time.Millisecond, Retries: 2,
		BackoffBase: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond, RetryBudget: 1, BreakerFailures: 3,
		BreakerCooldown: time.Second, MaxResponseBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + p.Addr + "/x"
	call := func() error {
		ctx, cancel := ctxFor(10 * time.Second)
		defer cancel()
		req, err := c.NewRequest(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		res, err := c.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		_, err = io.ReadAll(res.Body)
		return err
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}

	heal := p.stall()
	defer heal()
	took := within(t, "a call to a stalled dependency", 6*time.Second, func() {
		if call() == nil {
			t.Error("a stalled dependency cannot answer")
		}
	})
	t.Logf("a call with 3 attempts of 300ms gave up after %v", took.Round(time.Millisecond))
	var open error
	eventually(t, "the circuit opens", 15*time.Second, func() bool {
		open = call()
		return errors.Is(open, httpclient.ErrCircuitOpen)
	})
	fast := within(t, "a call with the circuit open", time.Second, func() {
		if !errors.Is(call(), httpclient.ErrCircuitOpen) {
			t.Error("with the circuit open the call is not attempted")
		}
	})
	if fast > 100*time.Millisecond {
		t.Errorf("an open circuit must fail at once: %v", fast)
	}

	heal()
	eventually(t, "the probe finds the dependency back", 15*time.Second, func() bool { return call() == nil })
}

// The outbox relay publishing to a stalled NATS: each publish gives up at
// the lease TTL, nothing is charged to the messages (a stalled broker is an
// outage, not a bad message), so none is parked even with max_attempts 2, and
// every message is delivered once the stall ends.
func TestChaosOutboxRelayThroughBrokerStall(t *testing.T) {
	e := engines[0]
	d := e.open(t, e.isolated(t, need(t, e.env)), db.MigrationSet{})
	p := chaosProxy(t, upstreamOf(t, need(t, "GRAFT_IT_NATS_URL")))
	relayBroker, err := gnats.New(gnats.Options{URL: "nats://" + p.Addr, Partitions: 2, PingInterval: time.Second, MaxPingsOut: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c, cc := ctxFor(5 * time.Second); defer cc(); _ = relayBroker.Close(c) })
	direct, err := gnats.New(gnats.Options{URL: need(t, "GRAFT_IT_NATS_URL"), Partitions: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c, cc := ctxFor(5 * time.Second); defer cc(); _ = direct.Close(c) })

	cfg := outbox.Config{Relay: true, PollInterval: 50 * time.Millisecond, BatchSize: 100, LeaseTTL: 2 * time.Second,
		Retention: time.Hour, InboxRetention: time.Hour, AutoMigrate: true, Broker: "default", MaxAttempts: 2}
	o, err := outbox.New(d, cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := o.Start(ctx); err != nil {
		t.Fatal(err)
	}
	topic := messaging.NewTopic[orderCreated](messagingtest.Topic(t))
	var mu sync.Mutex
	seen := map[int]bool{}
	sub, err := direct.Subscribe(ctx, messaging.SubscribeSpec{Topic: topic.Name(), Group: "g", StartAt: messaging.Earliest},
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
	defer func() { c, cc := ctxFor(5 * time.Second); defer cc(); _ = sub.Close(c) }()
	relay := outbox.NewRelay(o, cfg, relayBroker, quiet)
	rctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { _ = relay.Run(rctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()

	got := func() int { mu.Lock(); defer mu.Unlock(); return len(seen) }
	save := func(from, to int) {
		for i := from; i <= to; i++ {
			if err := d.Tx(ctx, func(ctx context.Context) error { return outbox.Publish(ctx, o, topic, orderCreated{ID: i}) }); err != nil {
				t.Fatalf("save %d: %v", i, err)
			}
		}
	}
	save(1, 10)
	eventually(t, "the first 10 events", 30*time.Second, func() bool { return got() == 10 })

	heal := p.stall()
	defer heal()
	save(11, 30)                // the business transactions do not depend on the broker
	time.Sleep(8 * time.Second) // several relay cycles give up against the stall
	if n, err := o.Parked(ctx); err != nil || n != 0 {
		t.Fatalf("a stalled broker must not park messages: %d parked (%v)", n, err)
	}
	heal()
	eventually(t, "every event is delivered after the stall", 90*time.Second, func() bool { return got() == 30 })
	if n, err := o.Parked(ctx); err != nil || n != 0 {
		t.Fatalf("parked after the stall: %d (%v)", n, err)
	}
}
