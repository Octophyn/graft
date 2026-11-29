package outbox

import "time"

// Config is the "outbox" configuration section.
type Config struct {
	// Relay turns the relay on in this process. It is safe on every instance:
	// the instances elect one active relay through a database lease.
	Relay bool `default:"true"`
	// PollInterval is how often the active relay looks for new messages.
	PollInterval time.Duration `config:"poll_interval" default:"500ms" validate:"min=1ms"`
	// BatchSize is the most messages published per cycle.
	BatchSize int `config:"batch_size" default:"100" validate:"min=1,max=10000"`
	// MaxAttempts parks a message after this many failed publishes: it stays in
	// graft_outbox (published_at NULL, attempts and last_error set) for
	// inspection, is reported by outbox_parked, and no longer holds back the
	// messages behind it. 0 retries for ever.
	MaxAttempts int `config:"max_attempts" default:"20" validate:"min=0"`
	// LeaseTTL is how long an instance stays the active relay without renewing.
	// If it dies, another takes over after at most this long.
	LeaseTTL time.Duration `config:"lease_ttl" default:"15s" validate:"min=1s"`
	// Retention keeps published rows this long for inspection before deletion.
	Retention time.Duration `default:"24h" validate:"min=1m"`
	// InboxRetention keeps deduplication records; it must comfortably exceed how
	// long your broker can redeliver a message.
	InboxRetention time.Duration `config:"inbox_retention" default:"168h" validate:"min=1m"`
	// RequireTransaction makes Publish fail outside db.Tx. The point of an outbox
	// is to commit the event with your data; turn this off only if you want the
	// relay's retries without that guarantee.
	RequireTransaction bool `config:"require_transaction" default:"true"`
	// Broker names the messaging broker the relay publishes to: "default" (the
	// Broker messaging.Module provides) or a name under messaging.brokers.
	Broker string `default:"default"`
	// AutoMigrate creates the tables at startup if missing.
	AutoMigrate bool `config:"auto_migrate" default:"true"`
}
