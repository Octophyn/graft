package messaging

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/Octophyn/graft/config"
)

// MemoryDriverName is the name of the built-in in-process driver.
const MemoryDriverName = "memory"

// OpenInput is what a Driver receives when its broker is opened.
type OpenInput struct {
	// Broker is the broker name ("default" or a name under messaging.brokers).
	Broker string
	// Prefix is the configuration prefix of the broker: "messaging" for the
	// default broker, "messaging.brokers.<name>" for the others. A driver reads
	// its own settings from Section(driverName).
	Prefix string
	// Config is the application configuration, for binding the driver's section.
	Config *config.Config
	Logger *slog.Logger
}

// Section returns the configuration section for a driver's settings, e.g.
// "messaging.kafka" for the default broker.
func (in OpenInput) Section(driver string) string { return in.Prefix + "." + driver }

// Driver opens brokers. Register one with WithDriver; select it with
// messaging.driver (default broker) or messaging.brokers.<name>.driver.
type Driver interface {
	// Name is the value used in configuration ("memory", "kafka", "nats"...).
	Name() string
	Open(ctx context.Context, in OpenInput) (Broker, error)
}

// BrokerDriver adapts a function to a Driver, which is all a custom broker
// integration needs (implement Broker, then register it):
//
//	messaging.Module(messaging.WithDriver(messaging.BrokerDriver("sqs",
//	    func(ctx context.Context, in messaging.OpenInput) (messaging.Broker, error) { ... })))
func BrokerDriver(name string, open func(ctx context.Context, in OpenInput) (Broker, error)) Driver {
	return funcDriver{name, open}
}

type funcDriver struct {
	name string
	open func(ctx context.Context, in OpenInput) (Broker, error)
}

func (d funcDriver) Name() string { return d.name }
func (d funcDriver) Open(ctx context.Context, in OpenInput) (Broker, error) {
	return d.open(ctx, in)
}

// memoryDriver reads "<prefix>.partitions" (default 4): for the default broker
// that is the existing messaging.partitions setting.
type memoryDriver struct{}

type memoryConfig struct {
	// Partitions per topic of the in-memory broker; messages with the same key go
	// to the same partition, in order.
	Partitions int `default:"4" validate:"min=1,max=1024"`
}

func (memoryDriver) Name() string { return MemoryDriverName }
func (memoryDriver) Open(_ context.Context, in OpenInput) (Broker, error) {
	mc, err := config.Bind[memoryConfig](in.Config, in.Prefix)
	if err != nil {
		return nil, err
	}
	return NewMemory(mc.Partitions), nil
}

func driverMap(ds []Driver) (map[string]Driver, error) {
	m := map[string]Driver{MemoryDriverName: memoryDriver{}}
	for _, d := range ds {
		if d == nil || d.Name() == "" {
			return nil, fmt.Errorf("messaging: a driver with an empty name was registered")
		}
		if _, dup := m[d.Name()]; dup {
			return nil, fmt.Errorf("messaging: driver %q is registered twice", d.Name())
		}
		m[d.Name()] = d
	}
	return m, nil
}

func driverNames(m map[string]Driver) string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func openWith(ctx context.Context, drivers map[string]Driver, driver string, in OpenInput) (Broker, error) {
	d, ok := drivers[driver]
	if !ok {
		return nil, fmt.Errorf("messaging: broker %q uses driver %q, which is not registered (registered: %s); add messaging.WithDriver(...) to messaging.Module",
			in.Broker, driver, driverNames(drivers))
	}
	b, err := d.Open(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("messaging: opening broker %q (driver %q): %w", in.Broker, driver, err)
	}
	return b, nil
}
