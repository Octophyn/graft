package nats

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
)

func TestDriverSelectedByConfigForDefaultAndNamedBrokers(t *testing.T) {
	s := startServer(t)
	cfg := config.FromMap(map[string]any{"messaging": map[string]any{
		"driver": "nats",
		"nats":   map[string]any{"url": s.ClientURL(), "memory": true, "partitions": 2},
		"brokers": map[string]any{"events": map[string]any{
			"driver": "nats", "nats": map[string]any{"url": s.ClientURL(), "memory": true, "partitions": 3}}},
	}})
	var def messaging.Broker
	var bs *messaging.Brokers
	app, err := graft.New(graft.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), graft.WithConfig(cfg),
		messaging.Module(Driver()), graft.NewModule("t", graft.Invoke(func(b messaging.Broker, x *messaging.Brokers) { def, bs = b, x })))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer app.Stop(context.Background())
	if def.(*Broker).o.Partitions != 2 {
		t.Fatal("the default broker reads messaging.nats")
	}
	ev, err := bs.Get("events")
	if err != nil {
		t.Fatal(err)
	}
	if ev.(*Broker).o.Partitions != 3 {
		t.Fatal("a named broker reads messaging.brokers.<name>.nats")
	}
}
