package messaging

import (
	"context"
	"log/slog"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// ModuleOption customises Module.
type ModuleOption func(*moduleOpts)

type moduleOpts struct {
	broker  Broker
	build   func(*config.Config, *slog.Logger) (Broker, error)
	drivers []Driver
	named   map[string]Broker
}

// WithDriver registers a broker driver, making its name valid in
// configuration (messaging.driver, messaging.brokers.<name>.driver). The
// built-in "memory" driver is always available.
//
//	messaging.Module(kafka.Driver())                       // messaging.driver: kafka
//	messaging.Module(messaging.WithDriver(mySQSDriver))    // your own
func WithDriver(d Driver) ModuleOption {
	return func(o *moduleOpts) { o.drivers = append(o.drivers, d) }
}

// WithNamedBroker supplies a ready broker under a name, retrievable from
// Brokers.Get. Use name "default" to replace the default broker's
// configuration entirely (equivalent to WithBroker).
func WithNamedBroker(name string, b Broker) ModuleOption {
	return func(o *moduleOpts) {
		if o.named == nil {
			o.named = map[string]Broker{}
		}
		o.named[strings.ToLower(name)] = b
	}
}

// WithBroker uses a ready driver (Kafka, NATS...) instead of the in-memory broker.
func WithBroker(b Broker) ModuleOption { return func(o *moduleOpts) { o.broker = b } }

// WithBrokerFunc builds the driver from configuration when the application
// starts, so the broker is chosen and tuned in YAML:
//
//	messaging.Module(messaging.WithBrokerFunc(kafka.FromConfig))   // reads messaging.kafka.*
//	messaging.Module(messaging.WithBrokerFunc(nats.FromConfig))    // reads messaging.nats.*
func WithBrokerFunc(f func(*config.Config, *slog.Logger) (Broker, error)) ModuleOption {
	return func(o *moduleOpts) { o.build = f }
}

// Module provides Config (section "messaging"), the Broker (in-memory unless
// WithBroker is given), the *Consumers runtime and its *Metrics.
//
// Register handlers with messaging.Subscribe from a graft.Invoke; publish with
// Topic.Publish(ctx, broker, value) (or through the outbox module, to publish
// reliably as part of a database transaction).
func Module(opts ...ModuleOption) graft.Module {
	var o moduleOpts
	for _, opt := range opts {
		opt(&o)
	}
	if def, ok := o.named[DefaultBroker]; ok && o.broker == nil {
		o.broker = def
	}
	cat := &catalog{}
	return graft.NewModule("messaging",
		graft.ProvideConfig[Config]("messaging"),
		graft.Supply(cat),
		graft.Supply(Drivers{list: o.drivers, named: o.named}),
		graft.Provide(
			NewMetrics,
			NewBrokers,
			func(cfg Config, c *config.Config, log *slog.Logger, set Drivers) (*brokerHolder, error) {
				h := &brokerHolder{b: o.broker, cfg: cfg}
				switch {
				case h.b != nil:
				case o.build != nil:
					b, err := o.build(c, log)
					if err != nil {
						return nil, err
					}
					h.b = b
				default: // chosen by messaging.driver
					drivers, err := driverMap(set.list)
					if err != nil {
						return nil, err
					}
					b, err := openWith(context.Background(), drivers, cfg.Driver,
						OpenInput{Broker: DefaultBroker, Prefix: "messaging", Config: c, Logger: log})
					if err != nil {
						return nil, err
					}
					h.b = b
				}
				return h, nil
			},
			func(h *brokerHolder) Broker { return h.broker() },
			func(b Broker, cfg Config, log *slog.Logger, m *Metrics, h *brokerHolder) *Consumers {
				if mem, ok := b.(*Memory); ok {
					m.lag = func() map[[2]string]int { return mem.AllLag() }
				}
				c := NewConsumers(b, cfg, log, m)
				cat.setConsumers(c)
				return c
			},
		),
	)
}

// brokerHolder lets the module build the default broker from config lazily and
// close it with the application.
type brokerHolder struct {
	b   Broker
	cfg Config
}

func (h *brokerHolder) broker() Broker {
	if h.b == nil {
		h.b = NewMemory(h.cfg.Partitions)
	}
	return h.b
}

// Stop closes the broker when the application stops.
func (h *brokerHolder) Stop(ctx context.Context) error {
	if h.b != nil {
		return h.b.Close(ctx)
	}
	return nil
}

// HealthName implements graft.HealthChecker.
func (h *brokerHolder) HealthName() string { return "messaging" }

// HealthCheck implements graft.HealthChecker: drivers that can report their
// own health (HealthCheck(ctx) error) are included in readiness.
func (h *brokerHolder) HealthCheck(ctx context.Context) error {
	if hc, ok := h.broker().(interface{ HealthCheck(context.Context) error }); ok {
		return hc.HealthCheck(ctx)
	}
	return nil
}
