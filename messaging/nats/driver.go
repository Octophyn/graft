package nats

import (
	"context"
	"fmt"

	"github.com/Octophyn/graft/messaging"
)

// DriverName is the value of messaging.driver (or messaging.brokers.<name>.driver)
// that selects this driver.
const DriverName = "nats"

// Driver registers the "nats" messaging driver. Its settings come from the
// broker's "nats" section: "messaging.nats" for the default broker,
// "messaging.brokers.<name>.nats" for a named one.
//
//	graft.Run(messaging.Module(nats.Driver()))   // with messaging.driver: nats
func Driver() messaging.ModuleOption { return messaging.WithDriver(driver{}) }

// DriverWith registers the "nats" driver like Driver, and calls customize with
// each broker's Options (read from its configuration section) before
// connecting. It is the place for what configuration cannot express:
// credentials fetched from a secret manager or signed by callbacks, a custom
// dialer, any nats.go option. in.Broker tells the brokers apart; in.Config
// gives access to your own keys.
//
//	nats.DriverWith(func(in messaging.OpenInput, o *nats.Options) error {
//	    o.Connect = append(o.Connect, natsgo.UserJWT(fetchJWT, sign))
//	    return nil
//	})
func DriverWith(customize func(in messaging.OpenInput, o *Options) error) messaging.ModuleOption {
	if customize == nil {
		panic("nats: DriverWith needs a function")
	}
	return messaging.WithDriver(driver{customize: customize})
}

type driver struct {
	customize func(messaging.OpenInput, *Options) error
}

func (driver) Name() string { return DriverName }

func (d driver) Open(_ context.Context, in messaging.OpenInput) (messaging.Broker, error) {
	o, err := OptionsFromSection(in.Config, in.Section(DriverName))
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
