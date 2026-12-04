package outbox

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
)

// Relay publishes committed outbox rows to the broker. Run it on every
// instance: they elect one active relay through a database lease, and the
// others stand by, taking over within the lease TTL if the active one dies.
//
// Rows are published oldest first, so messages with the same key keep the
// order in which their transactions inserted them. (Transactions that commit
// out of insertion order can be relayed out of order; if you need strict
// per-aggregate order, lock the aggregate row in the same transaction.)
type Relay struct {
	o     *Outbox
	cfg   Config
	pub   messaging.Publisher
	log   *slog.Logger
	lease *lease

	leader    atomic.Bool
	published atomic.Uint64
	failures  atomic.Uint64

	mu           sync.Mutex
	pendingAt    time.Time
	pendingN     int
	pendingAge   time.Duration
	parkedN      int
	lastCleanup  time.Time
	afterPublish func() error // test hook: runs between publishing and marking rows published
}

// NewRelay builds the relay.
func NewRelay(o *Outbox, cfg Config, pub messaging.Broker, log *slog.Logger) *Relay {
	host, _ := os.Hostname()
	holder := fmt.Sprintf("%.60s-%d-%x", host, os.Getpid(), rand.Uint32())
	return &Relay{o: o, cfg: cfg, pub: pub, log: log.With("component", "outbox"), lease: &lease{o: o, name: "outbox-relay", holder: holder, ttl: cfg.LeaseTTL}}
}

// IsLeader reports whether this instance is currently the active relay.
func (r *Relay) IsLeader() bool { return r.leader.Load() }

// Run is the relay loop.
func (r *Relay) Run(ctx context.Context) error {
	ctx = graft.Untraced(ctx) // the relay polls constantly; traces belong to the requests that wrote the messages
	if !r.cfg.Relay {
		<-ctx.Done()
		return nil
	}
	defer func() {
		// Give the lease up so a standby takes over at once rather than after the TTL.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if r.leader.Swap(false) {
			_ = r.lease.release(rctx)
		}
	}()
	backoff := r.cfg.PollInterval
	// Every step is bounded by the lease TTL: past it another instance may hold
	// the lease, and a reply lost to a dead database host would otherwise be
	// waited for until TCP gives up (about 15 minutes) with the relay idle.
	step := func() (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, r.cfg.LeaseTTL) }
	for ctx.Err() == nil {
		sctx, cancel := step()
		ok, err := r.lease.acquire(sctx)
		cancel()
		switch {
		case err != nil:
			if ctx.Err() == nil {
				r.log.Error("outbox lease check failed", "error", err)
			}
			r.leader.Store(false)
			r.sleep(ctx, backoff)
			continue
		case !ok:
			if r.leader.Swap(false) {
				r.log.Warn("outbox relay lost its lease; standing by")
			}
			r.sleep(ctx, r.cfg.PollInterval)
			continue
		}
		if !r.leader.Swap(true) {
			r.log.Info("outbox relay is now active", "holder", r.lease.holder)
		}
		sctx, cancel = step()
		n, err := r.cycle(sctx)
		cancel()
		switch {
		case err != nil:
			if ctx.Err() == nil {
				r.failures.Add(1)
				r.log.Error("publishing outbox messages failed; will retry", "error", err)
			}
			backoff = min(backoff*2, 10*time.Second)
			r.sleep(ctx, backoff)
			continue
		case n >= r.cfg.BatchSize:
			backoff = r.cfg.PollInterval
			continue // more are waiting
		}
		backoff = r.cfg.PollInterval
		sctx, cancel = step()
		r.cleanup(sctx)
		cancel()
		r.sleep(ctx, r.cfg.PollInterval)
	}
	return nil
}

func (r *Relay) sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// cycle publishes one batch and returns how many messages it handled.
func (r *Relay) cycle(ctx context.Context) (int, error) {
	o := r.o
	rows, err := db.QueryAll[row](ctx, o.d, "SELECT id, topic, msg_key, headers, body, created_at, attempts FROM graft_outbox WHERE published_at IS NULL AND "+o.live(1)+" ORDER BY created_at, id LIMIT "+o.ph(2), o.liveArg(), r.cfg.BatchSize)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	msgs := make([]messaging.Message, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, rw := range rows {
		m, err := rw.message()
		if err != nil { // a row that cannot be decoded will never publish: park it now
			r.park(ctx, rw, err)
			continue
		}
		msgs, ids = append(msgs, m), append(ids, rw.ID)
	}
	if len(msgs) == 0 {
		return len(rows), nil
	}
	if err := r.pub.Publish(ctx, msgs...); err != nil {
		return r.isolate(ctx, rows, msgs, ids, err)
	}
	if r.afterPublish != nil {
		if err := r.afterPublish(); err != nil {
			return 0, err // simulates a crash after publishing: the rows stay unpublished
		}
	}
	// Once the broker has the messages, recording that must not be skipped just
	// because we are shutting down, or the next relay would send them again.
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.markPublished(mctx, ids); err != nil {
		// The messages are out but not marked: they will be sent again, with the
		// same ids, so deduplicating consumers are unaffected.
		return 0, fmt.Errorf("marking %d messages published: %w", len(ids), err)
	}
	r.published.Add(uint64(len(ids)))
	return len(ids), nil
}

func (r *Relay) markPublished(ctx context.Context, ids []string) error {
	o := r.o
	args := []any{o.now()}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := o.d.Exec(ctx, "UPDATE graft_outbox SET published_at = "+o.ph(1)+" WHERE id IN ("+o.phs(2, len(ids))+")", args...)
	return err
}

// isolate runs after the broker refused a batch. It publishes the messages
// one by one, in order, to find out whether one message is the problem (too
// large, refused by the broker) or the broker is: only a message that fails
// while the broker demonstrably accepts others is charged an attempt, so an
// outage never parks anything.
//
// The broker counts as up when a message before the failing one was accepted
// in this cycle, or when the next message with a different key is: publishing
// that one early keeps every key's order, because everything between them
// shares the failing message's key.
func (r *Relay) isolate(ctx context.Context, rows []row, msgs []messaging.Message, ids []string, batchErr error) (int, error) {
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	finish := func(published []string) error {
		if len(published) == 0 {
			return nil
		}
		if err := r.markPublished(mctx, published); err != nil {
			return fmt.Errorf("marking %d messages published: %w", len(published), err)
		}
		r.published.Add(uint64(len(published)))
		return nil
	}
	for i := range msgs {
		err := r.pub.Publish(ctx, msgs[i])
		if err == nil {
			continue
		}
		published := append([]string(nil), ids[:i]...)
		up := i > 0
		if !up {
			for j := i + 1; j < len(msgs); j++ {
				if msgs[j].Key == msgs[i].Key {
					continue
				}
				if r.pub.Publish(ctx, msgs[j]) == nil {
					up = true
					published = append(published, ids[j])
				}
				break
			}
		}
		if ferr := finish(published); ferr != nil {
			return 0, ferr
		}
		if up {
			r.recordFailure(mctx, ids[i:i+1], err, true)
			r.parkIfExhausted(mctx, ids[i], err)
			return len(published), fmt.Errorf("broker rejected message %s (it accepts others: counted against it): %w", ids[i], err)
		}
		r.recordFailure(mctx, ids[i:], batchErr, false) // likely an outage: noted, not counted
		return len(published), fmt.Errorf("broker rejected a batch of %d: %w", len(msgs), batchErr)
	}
	// Each one went through on its own: the batch failure was transient.
	if err := finish(ids); err != nil {
		return 0, err
	}
	return len(ids), nil
}

// parkIfExhausted logs a message that has just used up its attempts.
func (r *Relay) parkIfExhausted(ctx context.Context, id string, cause error) {
	if r.cfg.MaxAttempts <= 0 {
		return
	}
	type att struct{ Attempts int }
	a, err := db.QueryOne[att](ctx, r.o.d, "SELECT attempts FROM graft_outbox WHERE id = "+r.o.ph(1), id)
	if err == nil && a.Attempts >= r.cfg.MaxAttempts {
		r.log.Error("outbox message parked: it failed every publish attempt and no longer holds back the others; inspect graft_outbox",
			"id", id, "attempts", a.Attempts, "error", cause)
	}
}

// park gives up on a row at once (it cannot be decoded).
func (r *Relay) park(ctx context.Context, rw row, cause error) {
	o := r.o
	text := cause.Error()
	if len(text) > 1000 {
		text = text[:1000]
	}
	_, _ = o.d.Exec(ctx, "UPDATE graft_outbox SET attempts = "+o.ph(1)+", last_error = "+o.ph(2)+" WHERE id = "+o.ph(3), o.liveArg(), text, rw.ID)
	r.log.Error("outbox message parked: it cannot be decoded; inspect graft_outbox", "id", rw.ID, "topic", rw.Topic, "error", cause)
}

// recordFailure notes the last error on rows; counted adds an attempt (only
// for a failure that is the message's own, see isolate).
func (r *Relay) recordFailure(ctx context.Context, ids []string, cause error, counted bool) {
	o := r.o
	text := cause.Error()
	if len(text) > 1000 {
		text = text[:1000]
	}
	args := []any{text}
	for _, id := range ids {
		args = append(args, id)
	}
	set := "last_error = " + o.ph(1)
	if counted {
		set = "attempts = attempts + 1, " + set
	}
	_, _ = o.d.Exec(ctx, "UPDATE graft_outbox SET "+set+" WHERE id IN ("+o.phs(2, len(ids))+")", args...)
}

// cleanup removes old published rows and old inbox records, at most once a minute.
func (r *Relay) cleanup(ctx context.Context) {
	r.mu.Lock()
	if time.Since(r.lastCleanup) < time.Minute {
		r.mu.Unlock()
		return
	}
	r.lastCleanup = time.Now()
	r.mu.Unlock()
	o := r.o
	now := o.now()
	if _, err := o.d.Exec(ctx, "DELETE FROM graft_outbox WHERE published_at IS NOT NULL AND published_at < "+o.ph(1), now.Add(-r.cfg.Retention)); err != nil && ctx.Err() == nil {
		r.log.Warn("cleaning published outbox rows failed", "error", err)
	}
	if _, err := o.d.Exec(ctx, "DELETE FROM graft_inbox WHERE processed_at < "+o.ph(1), now.Add(-r.cfg.InboxRetention)); err != nil && ctx.Err() == nil {
		r.log.Warn("cleaning the inbox failed", "error", err)
	}
}

// Metrics implements graft.MetricsSource.
func (r *Relay) Metrics() []graft.MetricSample {
	leader := 0.0
	if r.IsLeader() {
		leader = 1
	}
	out := []graft.MetricSample{
		{Name: "outbox_published_total", Help: "Messages the relay has published.", Kind: graft.Counter, Value: float64(r.published.Load())},
		{Name: "outbox_publish_failures_total", Help: "Relay cycles that failed.", Kind: graft.Counter, Value: float64(r.failures.Load())},
		{Name: "outbox_relay_active", Help: "1 if this instance is the active relay.", Kind: graft.Gauge, Value: leader},
	}
	r.mu.Lock()
	stale := time.Since(r.pendingAt) > 5*time.Second
	r.mu.Unlock()
	if stale {
		ctx, cancel := context.WithTimeout(graft.Untraced(context.Background()), time.Second)
		if n, age, err := r.o.Pending(ctx); err == nil {
			parked, _ := r.o.Parked(ctx)
			r.mu.Lock()
			r.pendingN, r.pendingAge, r.parkedN, r.pendingAt = n, age, parked, time.Now()
			r.mu.Unlock()
		}
		cancel()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.pendingAt.IsZero() {
		out = append(out,
			graft.MetricSample{Name: "outbox_pending", Help: "Messages waiting to be published.", Kind: graft.Gauge, Value: float64(r.pendingN)},
			graft.MetricSample{Name: "outbox_oldest_pending_seconds", Help: "Age of the oldest unpublished message: the relay's lag.", Kind: graft.Gauge, Value: r.pendingAge.Seconds()},
			graft.MetricSample{Name: "outbox_parked", Help: "Messages given up on after outbox.max_attempts (they stay in graft_outbox).", Kind: graft.Gauge, Value: float64(r.parkedN)})
	}
	return out
}
