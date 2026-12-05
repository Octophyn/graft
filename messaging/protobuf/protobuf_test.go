package protobuf

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Octophyn/graft/messaging"
)

func TestRoundTrip(t *testing.T) {
	c := Codec[*structpb.Struct]()
	in, _ := structpb.NewStruct(map[string]any{"order": "o-1", "total": 42.5, "paid": true})
	b, err := c.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if out.Fields["order"].GetStringValue() != "o-1" || out.Fields["total"].GetNumberValue() != 42.5 || c.ContentType() != "application/x-protobuf" {
		t.Fatalf("%v", out)
	}
	if out == in {
		t.Fatal("Decode makes a new message")
	}
	if _, err := c.Decode([]byte{0xff, 0xff, 0xff}); err == nil {
		t.Fatal("garbage is an error")
	}
}

// Through a topic on the in-memory broker: what a producer sends is what the
// consumer gets, with the content type recorded.
func TestOverATopic(t *testing.T) {
	topic := messaging.NewTopic[*timestamppb.Timestamp]("ticks", messaging.WithCodec(Codec[*timestamppb.Timestamp]()))
	b := messaging.NewMemory(1)
	defer b.Close(context.Background())
	got := make(chan messaging.Message, 1)
	sub, err := b.Subscribe(context.Background(), messaging.SubscribeSpec{Topic: "ticks", Group: "g"}, func(_ context.Context, d messaging.Delivery) {
		got <- d.Message
		_ = d.Ack()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close(context.Background())
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	if err := topic.Publish(context.Background(), b, timestamppb.New(at)); err != nil {
		t.Fatal(err)
	}
	m := <-got
	ts, err := Codec[*timestamppb.Timestamp]().Decode(m.Body)
	if err != nil || !ts.AsTime().Equal(at) || m.Headers[messaging.HeaderContentType] != ContentType {
		t.Fatalf("%v %v %v", ts, err, m.Headers)
	}
}
