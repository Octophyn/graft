// Package protobuf is a messaging codec for Protocol Buffers messages, so a
// topic can carry the same messages as a gRPC API or another team's
// protobuf-based services.
//
//	var Orders = messaging.NewTopic[*orderpb.OrderPlaced]("orders",
//	    messaging.WithCodec(protobuf.Codec[*orderpb.OrderPlaced]()))
//
// Payloads are plain protobuf binary (no schema-registry framing); the
// content-type header is "application/x-protobuf". Unknown fields are kept
// when a newer producer adds fields, as protobuf intends.
package protobuf

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/Octophyn/graft/messaging"
)

// ContentType is the value of the graft-content-type header of protobuf payloads.
const ContentType = "application/x-protobuf"

// Codec returns the protobuf codec of T, a generated message type such as
// *orderpb.OrderPlaced.
func Codec[T proto.Message]() messaging.Codec[T] { return codec[T]{} }

type codec[T proto.Message] struct{}

func (codec[T]) Encode(v T) ([]byte, error) {
	b, err := proto.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("protobuf: encoding %T: %w", v, err)
	}
	return b, nil
}

func (codec[T]) Decode(b []byte) (T, error) {
	var zero T
	// A generated message's ProtoReflect works on a nil pointer, which is
	// how a new, empty T is made without reflection on the Go type.
	v, ok := zero.ProtoReflect().Type().New().Interface().(T)
	if !ok {
		return zero, fmt.Errorf("protobuf: cannot make a %T", zero)
	}
	if err := proto.Unmarshal(b, v); err != nil {
		return zero, fmt.Errorf("protobuf: decoding %T: %w", zero, err)
	}
	return v, nil
}

func (codec[T]) ContentType() string { return ContentType }
