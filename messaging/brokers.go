package messaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/Octophyn/graft/config"
)

// DefaultBroker is the name of the broker configured by messaging.driver (the
// Broker that Module provides).
const DefaultBroker = "default"

var brokerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// Drivers is what Module collected from its options.
//
// Internal: exported so the module can inject it into NewBrokers.
type Drivers struct {
	list  []Driver
	named map[string]Broker
}

// Brokers gives access to more than one broker: the default one plus any named
// under messaging.brokers.<name>, each with its own driver, so an application
// can, for example, consume from Kafka and publish notifications to NATS.
//
//	b, err := brokers.Get("notifications")        // publish with topic.Publish(ctx, b, v)
//	c, err := brokers.Consumers("notifications")  // subscribe with messaging.Subscribe(c, ...)
//
// Named brokers are opened on first use and closed when the application stops;
// their consumers are started and drained with the application. Ask for
// consumers during wiring (graft.Invoke), before the application starts.
type Brokers struct {
	def     *brokerHolder
	defCons *Consumers
	cfg     Config
	raw     *config.Config
	log     *slog.Logger
	metrics *Metrics
	drivers map[string]Driver

	mu        sync.Mutex
	brokers   map[string]Broker
	consumers map[string]*Consumers
	started   bool
}

// NewBrokers builds the registry.
//
// Experimental: the parameters follow what the module wires together and may change in a minor release; use Module.
func NewBrokers(cfg Config, raw *config.Config, log *slog.Logger, m *Metrics, h *brokerHolder, dc *Consumers, set Drivers) (*Brokers, error) {
	drivers, err := driverMap(set.list)
	if err != nil {
		return nil, err
	}
	b := &Brokers{def: h, defCons: dc, cfg: cfg, raw: raw, log: log, metrics: m, drivers: drivers,
		brokers: map[string]Broker{}, consumers: map[string]*Consumers{}}
	for n, br := range set.named {
		if n != DefaultBroker {
			b.brokers[n] = br
		}
	}
	return b, nil
}

// Get returns the broker called name; "default" is the Broker that Module
// provides.
func (bs *Brokers) Get(name string) (Broker, error) {
	name = strings.ToLower(name)
	if name == DefaultBroker {
		return bs.def.broker(), nil
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if b, ok := bs.brokers[name]; ok {
		return b, nil
	}
	if !brokerName.MatchString(name) {
		return nil, fmt.Errorf("messaging: invalid broker name %q: use lowercase letters, digits, '-' and '_'", name)
	}
	prefix := "messaging.brokers." + name
	bc, err := config.Bind[brokerConfig](bs.raw, prefix)
	if err != nil {
		return nil, fmt.Errorf("messaging: broker %q is not configured (set %s.driver): %w", name, prefix, err)
	}
	b, err := openWith(context.Background(), bs.drivers, bc.Driver,
		OpenInput{Broker: name, Prefix: prefix, Config: bs.raw, Logger: bs.log})
	if err != nil {
		return nil, err
	}
	bs.brokers[name] = b
	return b, nil
}

type brokerConfig struct {
	// Driver selects the broker of this named instance (memory, kafka, nats,
	// rabbitmq, sqs); its keys go under the same prefix
	// (messaging.brokers.<name>.kafka.brokers).
	Driver string `validate:"required"`
}

// Consumers returns the consumer runtime of a named broker, created on first
// use and started with the application. For "default" it is the injected
// *Consumers. Handlers use the default messaging.* tuning (concurrency,
// attempts, backoff).
func (bs *Brokers) Consumers(name string) (*Consumers, error) {
	name = strings.ToLower(name)
	if name == DefaultBroker {
		return bs.defCons, nil
	}
	b, err := bs.Get(name)
	if err != nil {
		return nil, err
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if c, ok := bs.consumers[name]; ok {
		return c, nil
	}
	if bs.started {
		return nil, fmt.Errorf("messaging: consumers for broker %q must be requested during wiring, before the application starts", name)
	}
	c := NewConsumers(b, bs.cfg, bs.log, bs.metrics)
	bs.consumers[name] = c
	return c, nil
}

// Names lists the brokers opened so far, "default" first.
func (bs *Brokers) Names() []string {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	names := make([]string, 0, len(bs.brokers))
	for n := range bs.brokers {
		names = append(names, n)
	}
	sort.Strings(names)
	return append([]string{DefaultBroker}, names...)
}

// Start starts the consumers of the named brokers.
func (bs *Brokers) Start(ctx context.Context) error {
	bs.mu.Lock()
	bs.started = true
	cs := make(map[string]*Consumers, len(bs.consumers))
	for n, c := range bs.consumers {
		cs[n] = c
	}
	bs.mu.Unlock()
	for _, n := range sortedNames(cs) {
		if err := cs[n].Start(ctx); err != nil {
			return fmt.Errorf("broker %q: %w", n, err)
		}
	}
	return nil
}

// Stop drains the named brokers' consumers, then closes the brokers.
func (bs *Brokers) Stop(ctx context.Context) error {
	bs.mu.Lock()
	cs, brs := bs.consumers, bs.brokers
	bs.mu.Unlock()
	var errs []error
	for _, n := range sortedNames(cs) {
		if err := cs[n].Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("broker %q consumers: %w", n, err))
		}
	}
	for _, n := range sortedNames(brs) {
		if err := brs[n].Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("broker %q: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// HealthName implements graft.HealthChecker.
func (bs *Brokers) HealthName() string { return "brokers" }

// HealthCheck implements graft.HealthChecker: every opened named broker that
// can report its health must be healthy. (The default broker reports itself.)
func (bs *Brokers) HealthCheck(ctx context.Context) error {
	bs.mu.Lock()
	brs := make(map[string]Broker, len(bs.brokers))
	for n, b := range bs.brokers {
		brs[n] = b
	}
	bs.mu.Unlock()
	var errs []error
	for _, n := range sortedNames(brs) {
		if hc, ok := brs[n].(interface{ HealthCheck(context.Context) error }); ok {
			if err := hc.HealthCheck(ctx); err != nil {
				errs = append(errs, fmt.Errorf("broker %q: %w", n, err))
			}
		}
	}
	return errors.Join(errs...)
}
