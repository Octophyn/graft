package sqs

import (
	"context"
	"fmt"

	"github.com/Octophyn/graft/messaging"
)

// DriverName is the value of messaging.driver (or messaging.brokers.<name>.driver)
// that selects this driver.
const DriverName = "sqs"

// Driver registers the "sqs" messaging driver. Its settings come from the
// broker's "sqs" section: "messaging.sqs" for the default broker,
// "messaging.brokers.<name>.sqs" for a named one.
//
//	graft.Run(messaging.Module(sqs.Driver()))   // with messaging.driver: sqs
func Driver() messaging.ModuleOption { return messaging.WithDriver(driver{}) }

// DriverWith registers the "sqs" driver like Driver, and calls customize
// with each broker's Options (read from its configuration section) before
// using them: the place for what configuration cannot express, such as AWS
// credentials or a configuration built in code (Options.AWS).
func DriverWith(customize func(in messaging.OpenInput, o *Options) error) messaging.ModuleOption {
	if customize == nil {
		panic("sqs: DriverWith needs a function")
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
