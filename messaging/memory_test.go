package messaging_test

import (
	"testing"

	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/messagingtest"
)

// The in-memory broker is held to the same contract as every real driver.
func TestMemoryBrokerConforms(t *testing.T) {
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return messaging.NewMemory(4) })
}

func TestMemoryBrokerConformsWithOnePartition(t *testing.T) {
	messagingtest.Run(t, func(t *testing.T) messaging.Broker { return messaging.NewMemory(1) })
}
