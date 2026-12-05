package rabbitmq

import (
	"context"
	"fmt"

	"github.com/Octophyn/graft/messaging"
)

// DriverName is the value of messaging.driver (or messaging.brokers.<name>.driver)
// that selects this driver.
const DriverName = "rabbitmq"

// Driver registers the "rabbitmq" messaging driver. Its settings come from the
// broker's "rabbitmq" section: "messaging.rabbitmq" for the default broker,
// "messaging.brokers.<name>.rabbitmq" for a named one.
//
//	graft.Run(messaging.Module(rabbitmq.Driver()))   // with messaging.driver: rabbitmq
func Driver() messaging.ModuleOption { return messaging.WithDriver(driver{}) }

// DriverWith registers the "rabbitmq" driver like Driver, and calls customize
// with each broker's Options (read from its configuration section) before
// connecting: the place for what configuration cannot express, such as a TLS
// configuration built in code.
func DriverWith(customize func(in messaging.OpenInput, o *Options) error) messaging.ModuleOption {
	if customize == nil {
		panic("rabbitmq: DriverWith needs a function")
	}
	return messaging.WithDriver(driver{customize: customize})
}

type driver struct {
	customize func(messaging.OpenInput, *Options) error
}

func (driver) Name() string { return DriverName }

func (d driver) Open(_ context.Context, in messaging.OpenInput) (messaging.Broker, error) {
	o, err := OptionsFromSection(in.Config, in.Section(DriverName), in.Logger)
	if err != nil {
		return nil, err
	}
	if d.customize != nil {
		if err := d.customize(in, &o); err != nil {
			return nil, fmt.Errorf("%s: %w", in.Section(DriverName), err)
		}
	}
	return New(o)
}
