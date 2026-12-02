package kafka

import (
	"context"
	"fmt"

	"github.com/Octophyn/graft/messaging"
)

// DriverName is the value of messaging.driver (or messaging.brokers.<name>.driver)
// that selects this driver.
const DriverName = "kafka"

// Driver registers the "kafka" messaging driver. Its settings come from the
// broker's "kafka" section: "messaging.kafka" for the default broker,
// "messaging.brokers.<name>.kafka" for a named one.
//
//	graft.Run(messaging.Module(kafka.Driver()))   // with messaging.driver: kafka
func Driver() messaging.ModuleOption { return messaging.WithDriver(driver{}) }

// DriverWith registers the "kafka" driver like Driver, and calls customize
// with each broker's Options (read from its configuration section) before
// connecting. It is the place for what configuration cannot express: a SASL
// mechanism of your own or one needing another library (Kerberos), credentials
// from a cloud SDK or a secret manager, a custom dialer, any franz-go option.
// in.Broker tells the brokers apart; in.Config gives access to your own keys.
//
//	kafka.DriverWith(func(in messaging.OpenInput, o *kafka.Options) error {
//	    o.Extra = append(o.Extra, kgo.SASL(aws.ManagedStreamingIAM(fromSDK)))
//	    return nil
//	})
func DriverWith(customize func(in messaging.OpenInput, o *Options) error) messaging.ModuleOption {
	if customize == nil {
		panic("kafka: DriverWith needs a function")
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
