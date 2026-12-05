package lock

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// Module provides Config (section "lock") and the *Locker on the default
// database. Register db.Module() before it.
//
// Experimental: the lock API may change in a minor release.
func Module() graft.Module {
	return graft.NewModule("lock",
		graft.ProvideConfig[Config]("lock"),
		graft.Provide(func(d *db.DB, cfg Config, log *slog.Logger) (*Locker, error) { return New(d, cfg, log) }),
	)
}

// ElectionOption configures an Election.
//
// Experimental: the lock API may change in a minor release.
type ElectionOption func(*Election)

// TTL sets how long leadership survives a leader that stopped renewing it
// (default 15s): the longest a failover takes.
//
// Experimental: the lock API may change in a minor release.
func TTL(d time.Duration) ElectionOption { return func(e *Election) { e.ttl = d } }

// Election runs a function on one instance at a time: every instance
// campaigns for the lock, the one that holds it runs the function, and if it
// dies or loses the lock another takes over within the TTL. It is a
// graft.Runner; Leader registers one as a module.
//
// Experimental: the lock API may change in a minor release.
type Election struct {
	l      *Locker
	name   string
	ttl    time.Duration
	run    func(ctx context.Context) error
	leader atomic.Bool
}

// Election returns an Election for name that runs fn while this instance
// leads. fn's context is cancelled when leadership is lost or the application
// stops; fn should then return. When fn returns, leadership is given up and
// the instance campaigns again (an error is logged).
//
// Experimental: the lock API may change in a minor release.
func (l *Locker) Election(name string, fn func(ctx context.Context) error, opts ...ElectionOption) *Election {
	e := &Election{l: l, name: name, ttl: 15 * time.Second, run: fn}
	for _, o := range opts {
		o(e)
	}
	return e
}

// IsLeader reports whether this instance currently leads.
func (e *Election) IsLeader() bool { return e.leader.Load() }

// Run campaigns and leads until ctx is done.
func (e *Election) Run(ctx context.Context) error {
	ctx = graft.Untraced(ctx)
	log := e.l.log.With("election", e.name)
	for ctx.Err() == nil {
		lk, err := e.l.Acquire(ctx, e.name, e.ttl)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Warn("campaign failed; retrying", "error", err)
			sleep(ctx, e.ttl/3)
			continue
		}
		e.leader.Store(true)
		log.Info("leading", "fence", lk.Fence())
		runCtx, cancel := lk.Context(ctx)
		err = e.run(runCtx)
		cancel()
		e.leader.Store(false)
		relCtx, relCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = lk.Release(relCtx)
		relCancel()
		switch {
		case ctx.Err() != nil:
			log.Info("stopped leading: shutting down")
			return nil
		case errors.Is(context.Cause(runCtx), ErrLost):
			log.Warn("stopped leading: leadership lost")
		case err != nil:
			log.Error("stopped leading: the function failed", "error", err)
			sleep(ctx, e.ttl/3) // let another instance try
		default:
			log.Info("stopped leading: the function returned")
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Leader is a module that runs run on one instance of the application at a
// time, with T (any component, for example your service) injected:
//
//	graft.Run(db.Module(), lock.Module(),
//	    lock.Leader("billing-sync", (*Billing).Sync, lock.TTL(30*time.Second)))
//
// See Locker.Election for how run is called. It needs Module().
//
// Experimental: the lock API may change in a minor release.
func Leader[T any](name string, run func(t T, ctx context.Context) error, opts ...ElectionOption) graft.Module {
	return graft.NewModule("lock.leader."+name,
		graft.ProvideNamed("lock.leader."+name, func(l *Locker, t T) *Election {
			return l.Election(name, func(ctx context.Context) error { return run(t, ctx) }, opts...)
		}),
	)
}
