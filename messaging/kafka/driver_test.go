package kafka

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
)

func TestDriverSelectedByConfig(t *testing.T) {
	c := startCluster(t, 1)
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{
		"driver": "kafka",
		"kafka":  map[string]any{"brokers": c.ListenAddrs(), "partitions": 3, "session_timeout": "2s"},
	}})
	var def messaging.Broker
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), graft.WithConfig(cfg),
		messaging.Module(Driver()), graft.NewModule("t", graft.Invoke(func(b messaging.Broker) { def = b })))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())
	if def.(*Broker).o.Partitions != 3 {
		t.Fatal("messaging.driver: kafka must build the broker from messaging.kafka")
	}
}
