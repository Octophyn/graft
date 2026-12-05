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
//	reg, _ := avro.RegistryFromSection(cfg, "messaging.schema_registry")
//	var Orders = messaging.NewTopic[Order]("orders",
//	    messaging.WithCodec(avro.MustRegistryCodec[Order](reg, "orders-value", orderSchema)))
//
// Go struct fields map to Avro record fields by `avro:"name"` tags (else by
// name, case-insensitively); a nullable field (a union with null) is a
// pointer, a slice or a map; time.Time serves the timestamp and date
// logical types.
//
// Messages are untrusted input: every body is checked against the writer's
// schema before it is decoded (lengths and counts within the bytes received,
// no integer overflow, bounded nesting, at most MaxMessageBytes), so a crafted
// message cannot make a consumer allocate or loop out of proportion to its
// size.
package avro

import (
	"fmt"
	"reflect"

	"github.com/linkedin/goavro/v2"

	"github.com/Octophyn/graft/messaging"
)

// ContentType is the value of the graft-content-type header of Avro payloads.
const ContentType = "application/avro"

// compiled is a schema ready to encode and decode.
type compiled struct {
	n         *node
	c         *goavro.Codec
	canonical string
}

func compile(schema string) (*compiled, error) {
	n, canonical, err := parseSchema(schema)
	if err != nil {
		return nil, fmt.Errorf("avro: parsing the schema: %w", err)
	}
	c, err := goavro.NewCodec(canonical)
	if err != nil {
		return nil, fmt.Errorf("avro: parsing the schema: %w", err)
	}
	return &compiled{n: n, c: c, canonical: canonical}, nil
}

func (s *compiled) encode(v any) ([]byte, error) {
	native, err := toNative(s.n, reflect.ValueOf(v))
	if err != nil {
		return nil, err
	}
	return s.c.BinaryFromNative(nil, native)
}

// native decodes b, written with this schema, after validating it.
func (s *compiled) native(b []byte) (any, error) {
	if err := validate(s.n, b); err != nil {
		return nil, err
	}
	x, rest, err := s.c.NativeFromBinary(b)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("%w: %d bytes left over", errMalformed, len(rest))
	}
	return x, nil
}

func decodeInto[T any](s *compiled, x any) (T, error) {
	var v T
	if err := fromNative(s.n, x, reflect.ValueOf(&v).Elem()); err != nil {
		return v, err
	}
	return v, nil
}

// Codec returns a codec that writes and reads T as Avro binary with schema
// (the JSON of an Avro schema). An invalid schema is an error.
func Codec[T any](schema string) (messaging.Codec[T], error) {
	s, err := compile(schema)
	if err != nil {
		return nil, err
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

type plainCodec[T any] struct{ s *compiled }

func (c plainCodec[T]) Encode(v T) ([]byte, error) {
	b, err := c.s.encode(v)
	if err != nil {
		return nil, fmt.Errorf("avro: encoding %T: %w", v, err)
	}
	return b, nil
}

func (c plainCodec[T]) Decode(b []byte) (T, error) {
	x, err := c.s.native(b)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("avro: decoding %T: %w", zero, err)
	}
	v, err := decodeInto[T](c.s, x)
	if err != nil {
		return v, fmt.Errorf("avro: decoding %T: %w", v, err)
	}
	return v, nil
}

func (plainCodec[T]) ContentType() string { return ContentType }
