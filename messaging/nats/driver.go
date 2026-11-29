package nats

import (
	"context"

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

type driver struct{}

func (driver) Name() string { return DriverName }

func (driver) Open(_ context.Context, in messaging.OpenInput) (messaging.Broker, error) {
	return FromSection(in.Config, in.Section(DriverName), in.Logger)
}
