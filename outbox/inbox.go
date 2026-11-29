package outbox

import (
	"context"
	"errors"
	"time"

	"github.com/Octophyn/graft/messaging"
)

// Inbox makes message handling idempotent for database side effects. It
// records each message id a consumer has processed, in the same transaction as
// the handler's own writes: a redelivered message finds its id already
// recorded and is skipped, and a handler that fails rolls back its inbox row
// together with its writes, so the retry starts clean.
//
//	messaging.Subscribe(c, OrderCreated, "billing", outbox.Idempotent(inbox, "billing", func(ctx context.Context, o Created) error {
//	    return invoices.Insert(ctx, ...) // runs inside the inbox transaction
//	}))
type Inbox struct {
	o *Outbox
}

// NewInbox builds the inbox.
func NewInbox(o *Outbox) *Inbox { return &Inbox{o: o} }

// Once runs fn in a transaction unless this consumer has already processed the
// message in ctx (see messaging.MetaFrom). It returns nil for a duplicate.
func (in *Inbox) Once(ctx context.Context, consumer string, fn func(ctx context.Context) error) error {
	meta, ok := messaging.MetaFrom(ctx)
	if !ok || meta.ID == "" {
		return errors.New("outbox: Inbox.Once needs a message context (call it from a messaging handler)")
	}
	o := in.o
	return o.d.Tx(ctx, func(ctx context.Context) error {
		res, err := o.d.Exec(ctx, "INSERT INTO graft_inbox (consumer, message_id, processed_at) VALUES ("+o.phs(1, 3)+")"+o.ignoreDuplicate("consumer", "message_id"),
			consumer, meta.ID, time.Now().UTC())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return nil // already processed: a redelivery
		}
		return fn(ctx)
	})
}

// Idempotent wraps a typed handler so it runs at most once per message id for
// the given consumer name, atomically with the handler's database writes.
func Idempotent[T any](in *Inbox, consumer string, h func(ctx context.Context, v T) error) func(ctx context.Context, v T) error {
	return func(ctx context.Context, v T) error {
		return in.Once(ctx, consumer, func(ctx context.Context) error { return h(ctx, v) })
	}
}
