package outbox

import (
	"fmt"
	"log/slog"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
)

// Module provides Config (section "outbox"), *Outbox, *Inbox and the *Relay.
//
// It needs db.Module() and messaging.Module() (for the Broker the relay
// publishes to). Register db.Module() before it so tables are created on a
// started database.
func Module() graft.Module {
	return graft.NewModule("outbox",
		graft.ProvideConfig[Config]("outbox"),
		graft.Provide(
			func(d *db.DB, cfg Config, log *slog.Logger) (*Outbox, error) { return New(d, cfg, log) },
			NewInbox,
			newRelayFor,
		),
	)
}

// newRelayFor builds the relay on the broker named by outbox.broker.
func newRelayFor(o *Outbox, cfg Config, def messaging.Broker, brokers *messaging.Brokers, log *slog.Logger) (*Relay, error) {
	pub := def
	if cfg.Broker != "" && cfg.Broker != messaging.DefaultBroker {
		b, err := brokers.Get(cfg.Broker)
		if err != nil {
			return nil, fmt.Errorf("outbox: outbox.broker %q: %w", cfg.Broker, err)
		}
		pub = b
	}
	return NewRelay(o, cfg, pub, log), nil
}
