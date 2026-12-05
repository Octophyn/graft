// Package lock provides distributed locks and leader election on the
// application's database (Postgres, MySQL or SQLite), with no extra
// infrastructure.
//
// A lock is a row in the graft_locks table with a holder and an expiry. The
// holder renews it in the background (every third of its TTL); if the process
// dies, the lock expires and another instance can take it. Every change of
// holder increments the lock's fencing token (Lock.Fence), which storage can
// check to refuse writes from a holder that stalled and lost the lock.
//
//	l, err := locker.TryAcquire(ctx, "nightly-report", 30*time.Second)
//	if errors.Is(err, lock.ErrHeld) {
//	    return nil // another instance is running it
//	}
//	defer l.Release(ctx)
//	ctx, cancel := l.Context(ctx) // cancelled if the lock is lost
//	defer cancel()
//
// Expiry is by the instances' clocks: keep them synchronised (NTP) to well
// within the TTL. A holder that stalls longer than the TTL (a long GC pause, a
// frozen VM) can briefly overlap with its successor; Lost and Context tell it
// as soon as a renewal finds out, and the fencing token lets storage reject it.
//
// Experimental: the lock API may change in a minor release.
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// ErrHeld is returned by TryAcquire and Do when another holder has the lock.
//
// Experimental: the lock API may change in a minor release.
var ErrHeld = errors.New("lock: held by another instance")

// ErrLost is the cause of a Lock's context when the lock was lost (a renewal
// found another holder, or could not reach the database before it expired).
//
// Experimental: the lock API may change in a minor release.
var ErrLost = errors.New("lock: lost")

const (
	maxName = 191 // fits a MySQL utf8mb4 index
	minTTL  = 200 * time.Millisecond

	locksDDL = `CREATE TABLE IF NOT EXISTS graft_locks (
	name       VARCHAR(191) PRIMARY KEY,
	holder     VARCHAR(128) NOT NULL,
	fence      BIGINT       NOT NULL,
	expires_at TIMESTAMP    NOT NULL
)`
)

// released is the expiry written by Release: in the past, so anyone can take
// the lock at once, while the row (and its fencing token) stays.
var released = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// Config is the "lock" configuration section.
//
// Experimental: the lock API may change in a minor release.
type Config struct {
	// AutoMigrate creates the graft_locks table at startup. Turn it off where
	// the application has no DDL rights, and create the table with Schema.
	AutoMigrate bool `config:"auto_migrate" default:"true"`
}

// Locker takes locks on one database.
//
// Experimental: the lock API may change in a minor release.
type Locker struct {
	d     *db.DB
	log   *slog.Logger
	mysql bool
	now   func() time.Time
	host  string

	mu       sync.Mutex
	migrated bool
	auto     bool
}

// New returns a Locker on d. The graft_locks table is created on first use
// (or by Start) unless cfg.AutoMigrate is off.
//
// Experimental: the lock API may change in a minor release.
func New(d *db.DB, cfg Config, log *slog.Logger) (*Locker, error) {
	name := d.Dialect().Name()
	switch name {
	case "postgres", "mysql", "sqlite":
	default:
		return nil, fmt.Errorf("lock: the %s dialect is not supported (supported: postgres, mysql and sqlite)", name)
	}
	if log == nil {
		log = slog.Default()
	}
	host, _ := os.Hostname()
	return &Locker{d: d, log: log.With("component", "lock"), mysql: name == "mysql",
		now: func() time.Time { return time.Now().UTC() }, host: fmt.Sprintf("%.60s-%d", host, os.Getpid()), auto: cfg.AutoMigrate}, nil
}

// Schema returns the DDL of the graft_locks table for the dialect ("postgres",
// "mysql" or "sqlite"), for a migration of your own when AutoMigrate is off.
//
// Experimental: the lock API may change in a minor release.
func Schema(dialect string) string {
	if dialect == "mysql" {
		return strings.Replace(locksDDL, "TIMESTAMP   ", "DATETIME(6)", 1)
	}
	return locksDDL
}

// Start creates the table when auto_migrate is on.
func (l *Locker) Start(ctx context.Context) error { return l.migrate(graft.Untraced(ctx)) }

func (l *Locker) migrate(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.migrated || !l.auto {
		return nil
	}
	ddl := Schema("postgres")
	if l.mysql {
		ddl = Schema("mysql")
	}
	if _, err := l.d.Exec(ctx, ddl); err != nil {
		// Instances starting together race on CREATE TABLE IF NOT EXISTS
		// (Postgres can fail one with a duplicate key on its catalog): if the
		// table is there now, another instance created it.
		if _, qerr := l.d.Exec(ctx, "SELECT 1 FROM graft_locks WHERE 1 = 0"); qerr != nil {
			return fmt.Errorf("lock: creating graft_locks: %w", err)
		}
	}
	l.migrated = true
	return nil
}

func (l *Locker) ph(n int) string { return l.d.Dialect().Placeholder(n) }

// TryAcquire takes the lock if it is free (or expired) and returns ErrHeld if
// another holder has it. The lock is renewed in the background until Release;
// ttl is how long it survives its holder (at least 200ms; seconds are usual).
//
// Experimental: the lock API may change in a minor release.
func (l *Locker) TryAcquire(ctx context.Context, name string, ttl time.Duration) (*Lock, error) {
	if name == "" || len(name) > maxName {
		return nil, fmt.Errorf("lock: a name must have 1 to %d bytes", maxName)
	}
	if ttl < minTTL {
		return nil, fmt.Errorf("lock: ttl %v is under the minimum of %v", ttl, minTTL)
	}
	ctx = graft.Untraced(ctx)
	if err := l.migrate(ctx); err != nil {
		return nil, err
	}
	holder, err := l.holder()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	now := l.now()
	// Take an expired (or released) lock, moving its fencing token on.
	res, err := l.d.Exec(ctx, "UPDATE graft_locks SET holder = "+l.ph(1)+", expires_at = "+l.ph(2)+", fence = fence + 1 WHERE name = "+l.ph(3)+" AND expires_at < "+l.ph(4),
		holder, now.Add(ttl), name, now)
	if err != nil {
		return nil, fmt.Errorf("lock: acquiring %q: %w", name, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// No such row yet, or held: insert, which only one instance can do.
		res, err = l.d.Exec(ctx, "INSERT INTO graft_locks (name, holder, fence, expires_at) VALUES ("+l.ph(1)+", "+l.ph(2)+", 1, "+l.ph(3)+")"+l.ignoreDuplicate(),
			name, holder, now.Add(ttl))
		if err != nil {
			return nil, fmt.Errorf("lock: acquiring %q: %w", name, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, ErrHeld
		}
	}
	var fence int64
	if err := l.d.QueryRow(ctx, "SELECT fence FROM graft_locks WHERE name = "+l.ph(1)+" AND holder = "+l.ph(2), name, holder).Scan(&fence); err != nil {
		return nil, fmt.Errorf("lock: reading the fencing token of %q: %w", name, err)
	}
	lk := &Lock{l: l, name: name, holder: holder, fence: fence, ttl: ttl,
		lost: make(chan struct{}), stop: make(chan struct{}), stopped: make(chan struct{}), deadline: start.Add(ttl)}
	go lk.renew()
	return lk, nil
}

// Acquire waits for the lock until ctx is done, then returns ctx's error.
//
// Experimental: the lock API may change in a minor release.
func (l *Locker) Acquire(ctx context.Context, name string, ttl time.Duration) (*Lock, error) {
	wait := min(max(ttl/10, 50*time.Millisecond), time.Second)
	for {
		lk, err := l.TryAcquire(ctx, name, ttl)
		if !errors.Is(err, ErrHeld) {
			return lk, err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// Do runs fn if it can take the lock, and returns ErrHeld if another holder
// has it. fn's context is cancelled if the lock is lost, and the error then
// wraps ErrLost. The lock is released when fn returns.
//
// Experimental: the lock API may change in a minor release.
func (l *Locker) Do(ctx context.Context, name string, ttl time.Duration, fn func(ctx context.Context, fence int64) error) error {
	lk, err := l.TryAcquire(ctx, name, ttl)
	if err != nil {
		return err
	}
	runCtx, cancel := lk.Context(ctx)
	err = fn(runCtx, lk.Fence())
	cancel()
	relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer relCancel()
	_ = lk.Release(relCtx)
	if lk.isLost() {
		return errors.Join(ErrLost, err)
	}
	return err
}

func (l *Locker) ignoreDuplicate() string {
	if l.mysql {
		return " ON DUPLICATE KEY UPDATE name = name"
	}
	return " ON CONFLICT (name) DO NOTHING"
}

// holder identifies one acquisition: host, process and a random part, so two
// acquisitions never share a holder, even in one process.
func (l *Locker) holder() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return l.host + "-" + hex.EncodeToString(b), nil
}

// Lock is a held lock. Release it when done.
//
// Experimental: the lock API may change in a minor release.
type Lock struct {
	l      *Locker
	name   string
	holder string
	fence  int64
	ttl    time.Duration

	lost     chan struct{}
	lostOnce sync.Once
	stop     chan struct{}
	stopOnce sync.Once
	stopped  chan struct{}
	deadline time.Time // local (monotonic) time by which the last renewal expires
}

// Name returns the lock's name.
func (lk *Lock) Name() string { return lk.name }

// Fence returns the fencing token: it is larger for every new holder of the
// lock, so storage that remembers the largest it has seen can refuse a write
// carrying a smaller one (from a holder that lost the lock without knowing).
func (lk *Lock) Fence() int64 { return lk.fence }

// Lost is closed when the lock is lost: a renewal found another holder, or
// could not reach the database before the lock expired.
func (lk *Lock) Lost() <-chan struct{} { return lk.lost }

// Context returns a context cancelled (with cause ErrLost) if the lock is
// lost, or when parent is done.
func (lk *Lock) Context(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	go func() {
		select {
		case <-lk.lost:
			cancel(ErrLost)
		case <-ctx.Done():
		}
	}()
	return ctx, func() { cancel(context.Canceled) }
}

// Release gives the lock up so another instance can take it at once. It is
// safe to call more than once, and after the lock was lost.
func (lk *Lock) Release(ctx context.Context) error {
	lk.stopOnce.Do(func() { close(lk.stop) })
	<-lk.stopped
	if lk.isLost() {
		return nil
	}
	l := lk.l
	_, err := l.d.Exec(graft.Untraced(ctx), "UPDATE graft_locks SET expires_at = "+l.ph(1)+" WHERE name = "+l.ph(2)+" AND holder = "+l.ph(3),
		released, lk.name, lk.holder)
	if err != nil {
		return fmt.Errorf("lock: releasing %q: %w", lk.name, err)
	}
	return nil
}

func (lk *Lock) isLost() bool {
	select {
	case <-lk.lost:
		return true
	default:
		return false
	}
}

func (lk *Lock) markLost() { lk.lostOnce.Do(func() { close(lk.lost) }) }

// renew extends the lock every third of its TTL until Release, and declares
// it lost when another holder has it or the last successful renewal expires.
func (lk *Lock) renew() {
	defer close(lk.stopped)
	every := lk.ttl / 3
	t := time.NewTicker(every)
	defer t.Stop()
	l := lk.l
	for {
		select {
		case <-lk.stop:
			return
		case <-t.C:
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), every)
		res, err := l.d.Exec(ctx, "UPDATE graft_locks SET expires_at = "+l.ph(1)+" WHERE name = "+l.ph(2)+" AND holder = "+l.ph(3),
			l.now().Add(lk.ttl), lk.name, lk.holder)
		cancel()
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				l.log.Warn("lock lost: another instance holds it", "lock", lk.name)
				lk.markLost()
				return
			}
			lk.deadline = start.Add(lk.ttl)
			continue
		}
		if time.Now().After(lk.deadline) {
			l.log.Warn("lock lost: it could not be renewed before it expired", "lock", lk.name, "error", err)
			lk.markLost()
			return
		}
		l.log.Warn("lock renewal failed; retrying", "lock", lk.name, "error", err)
	}
}
