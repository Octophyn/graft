// Package avro is a messaging codec for Apache Avro, plain or with a schema
// registry (Confluent Schema Registry and the registries compatible with its
// API: Redpanda, Apicurio, Karapace).
//
// Plain, with the schema in code (both sides must use compatible schemas):
//
//	var Orders = messaging.NewTopic[Order]("orders",
//	    messaging.WithCodec(avro.MustCodec[Order](orderSchema)))
//
// With a registry, the standard wire format (a zero byte, the 4-byte schema
// id, the Avro body): the schema is registered under its subject on the first
// publish, and a consumer decodes a message written with an older (or newer)
// compatible schema into its own, by Avro schema resolution:
//
//	reg, _ := avro.NewRegistry(avro.RegistryOptions{URL: "https://registry:8081", Username: ..., Password: ...})
//	var Orders = messaging.NewTopic[Order]("orders",
//	    messaging.WithCodec(avro.MustRegistryCodec[Order](reg, "orders-value", orderSchema)))
//
// Go values map to Avro through `avro:"name"` struct tags (see
// github.com/hamba/avro/v2).
package avro

import (
	"fmt"

	hamba "github.com/hamba/avro/v2"

	"github.com/Octophyn/graft/messaging"
)

// ContentType is the value of the graft-content-type header of Avro payloads.
const ContentType = "application/avro"

// Codec returns a codec that writes and reads T as Avro binary with schema
// (the JSON of an Avro schema). An invalid schema is an error.
func Codec[T any](schema string) (messaging.Codec[T], error) {
	s, err := hamba.Parse(schema)
	if err != nil {
		return nil, fmt.Errorf("avro: parsing the schema: %w", err)
	}
	return plainCodec[T]{s: s}, nil
}

// MustCodec is Codec for package-level topics: it panics on an invalid schema.
func MustCodec[T any](schema string) messaging.Codec[T] {
	c, err := Codec[T](schema)
	if err != nil {
		panic(err)
	}
	return c
}

type plainCodec[T any] struct{ s hamba.Schema }

func (c plainCodec[T]) Encode(v T) ([]byte, error) {
	b, err := hamba.Marshal(c.s, v)
	if err != nil {
		return nil, fmt.Errorf("avro: encoding %T: %w", v, err)
	}
	return b, nil
}

func (c plainCodec[T]) Decode(b []byte) (T, error) {
	var v T
	if err := hamba.Unmarshal(c.s, b, &v); err != nil {
		return v, fmt.Errorf("avro: decoding %T: %w", v, err)
	}
	return v, nil
}

func (plainCodec[T]) ContentType() string { return ContentType }
