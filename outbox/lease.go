package outbox

import (
	"context"
	"time"
)

// lease is a database-backed lock with an expiry: whoever holds it is the only
// active instance for that name. It is how the relay elects a leader without any
// extra infrastructure.
//
// The holder renews it regularly. If the holder dies, the lease simply expires
// and another instance takes over. Because expiry is by clock, a holder that
// stalls longer than the TTL can briefly overlap with its successor; the
// outbox tolerates that (at-least-once publishing, deduplicated by message id).
type lease struct {
	o      *Outbox
	name   string
	holder string
	ttl    time.Duration
}

// acquire takes or renews the lease, reporting whether this holder has it.
func (l *lease) acquire(ctx context.Context) (bool, error) {
	now := l.o.now()
	if l.o.mysql {
		return l.acquireMySQL(ctx, now)
	}
	// One atomic upsert: insert if free, take over if expired, renew if ours.
	res, err := l.o.d.Exec(ctx, "INSERT INTO graft_leases (name, holder, expires_at) VALUES ("+l.o.phs(1, 3)+") "+
		"ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at "+
		"WHERE graft_leases.holder = excluded.holder OR graft_leases.expires_at < "+l.o.ph(4),
		l.name, l.holder, now.Add(l.ttl), now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// acquireMySQL does what the upsert does in two statements, as MySQL's upsert
// cannot make the update conditional. Each statement is atomic, so two
// instances cannot both win: the UPDATE takes an expired (or our own) lease,
// and when no row exists the INSERT succeeds for exactly one of them.
func (l *lease) acquireMySQL(ctx context.Context, now time.Time) (bool, error) {
	o := l.o
	res, err := o.d.Exec(ctx, "UPDATE graft_leases SET holder = "+o.ph(1)+", expires_at = "+o.ph(2)+
		" WHERE name = "+o.ph(3)+" AND (holder = "+o.ph(4)+" OR expires_at < "+o.ph(5)+")",
		l.holder, now.Add(l.ttl), l.name, l.holder, now)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	res, err = o.d.Exec(ctx, "INSERT INTO graft_leases (name, holder, expires_at) VALUES ("+o.phs(1, 3)+")"+o.ignoreDuplicate("name"),
		l.name, l.holder, now.Add(l.ttl))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// release gives the lease up so another instance can take over immediately.
func (l *lease) release(ctx context.Context) error {
	_, err := l.o.d.Exec(ctx, "DELETE FROM graft_leases WHERE name = "+l.o.ph(1)+" AND holder = "+l.o.ph(2), l.name, l.holder)
	return err
}
