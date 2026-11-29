package kafka

import (
	"context"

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

type driver struct{}

func (driver) Name() string { return DriverName }

func (driver) Open(_ context.Context, in messaging.OpenInput) (messaging.Broker, error) {
	return FromSection(in.Config, in.Section(DriverName), in.Logger)
}
