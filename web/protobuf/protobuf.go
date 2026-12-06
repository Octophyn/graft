// Package protobuf serves and accepts protobuf (application/x-protobuf) on a
// web.Router, for endpoints whose request body and response are generated
// protobuf messages:
//
//	graft.Run(web.Module(), protobuf.Module(), ...)
//
//	web.Post(r, "/orders", web.Endpoint[CreateOrder, *pb.Order]{...})   // CreateOrder{Body web.Body[*pb.NewOrder]}
//
// The response is the Graft envelope as a protobuf message (envelope.proto,
// graft.web.v1.Envelope) whose data field holds the endpoint's message
// serialized; a failure's data is a google.protobuf.Value with the
// violations or details, so a client decodes one envelope type and then the
// message it expects (DecodeEnvelope, Envelope.Unpack). The format is offered
// only for endpoints whose types are messages: elsewhere a client asking for
// it gets 406 (415 for a body). JSON stays available on every endpoint.
package protobuf

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// MediaType is the media type of protobuf bodies.
const MediaType = "application/x-protobuf"

// Format returns the protobuf web.Format.
//
// Experimental: request decoders may change in a minor release.
func Format() web.Format { return format{} }

// Register adds protobuf to r (both directions).
//
// Experimental: request decoders may change in a minor release.
func Register(r *web.Router) {
	r.RegisterFormat(format{})
	r.RegisterDecoder("application/protobuf", format{})
}

// Module registers protobuf on the application's router.
//
// Experimental: request decoders may change in a minor release.
func Module() graft.Module {
	return graft.NewModule("web-protobuf", graft.Invoke(Register))
}

type format struct{}

var messageType = reflect.TypeFor[proto.Message]()

func (format) MediaType() string { return MediaType }

// Handles reports a generated message type (a pointer to its struct).
func (format) Handles(t reflect.Type) bool { return t.Implements(messageType) }

// Encode writes the envelope v as a graft.web.v1.Envelope.
func (format) Encode(w io.Writer, v any) error {
	env, ok := v.(web.Envelope[any])
	if !ok {
		return fmt.Errorf("protobuf: expected the response envelope, got %T", v)
	}
	var b []byte
	str := func(n protowire.Number, s string) {
		if s != "" {
			b = protowire.AppendTag(b, n, protowire.BytesType)
			b = protowire.AppendString(b, s)
		}
	}
	str(1, env.Status)
	str(2, env.Msg)
	str(3, env.Code)
	str(4, env.RequestID)
	str(5, env.TraceID)
	if env.Data != nil {
		data, err := encodeData(env.Data)
		if err != nil {
			return err
		}
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendBytes(b, data)
	}
	_, err := w.Write(b)
	return err
}

func encodeData(v any) ([]byte, error) {
	if m, ok := v.(proto.Message); ok {
		if reflect.ValueOf(m).IsNil() {
			return nil, nil
		}
		return proto.MarshalOptions{Deterministic: true}.Marshal(m)
	}
	// A failure's violations or details: their JSON form as a Value.
	js, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var x any
	if err := json.Unmarshal(js, &x); err != nil {
		return nil, err
	}
	val, err := structpb.NewValue(x)
	if err != nil {
		return nil, err
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(val)
}

// Decode reads a protobuf body into v, a pointer to the body's message
// pointer. strict refuses fields the message does not declare (unknown
// fields), at any depth.
func (format) Decode(r io.Reader, v any, strict bool) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.Elem().Kind() != reflect.Pointer || !rv.Elem().Type().Implements(messageType) {
		return fmt.Errorf("protobuf: cannot decode into %T", v)
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return err // a *http.MaxBytesError becomes 413
	}
	if len(raw) == 0 {
		return nil
	}
	el := rv.Elem()
	if el.IsNil() {
		el.Set(reflect.New(el.Type().Elem()))
	}
	m := el.Interface().(proto.Message)
	if err := proto.Unmarshal(raw, m); err != nil {
		return errs.BadRequest("INVALID_BODY", "malformed protobuf: "+err.Error())
	}
	if strict {
		if path := unknownField(m.ProtoReflect()); path != "" {
			return errs.BadRequest("INVALID_BODY", "invalid request body").With("violations", []web.Violation{
				{Field: path, In: "body", Rule: "unknown", Message: "is not a field of the message"}})
		}
	}
	return nil
}

// unknownField returns where a message holds fields its type does not
// declare, or "". The path is built only for the field found, on the way back
// up, so the walk costs no more than the message's size.
func unknownField(m protoreflect.Message) string {
	path, found := unknownPath(m)
	if !found {
		return ""
	}
	if len(path) == 0 {
		return "(message)"
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	var b strings.Builder
	for _, seg := range path {
		if b.Len() > 0 && seg[0] != '[' {
			b.WriteByte('.')
		}
		b.WriteString(seg)
	}
	return b.String()
}

// unknownPath reports whether m or a message inside it has unknown fields,
// and the path to it, innermost segment first.
func unknownPath(m protoreflect.Message) ([]string, bool) {
	if len(m.GetUnknown()) > 0 {
		return nil, true
	}
	var path []string
	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			l := v.List()
			for i := range l.Len() {
				if p, ok := unknownPath(l.Get(i).Message()); ok {
					path, found = append(p, "["+strconv.Itoa(i)+"]", string(fd.Name())), true
					return false
				}
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				if p, ok := unknownPath(mv.Message()); ok {
					path, found = append(p, "["+k.String()+"]", string(fd.Name())), true
				}
				return !found
			})
		case fd.Message() != nil && !fd.IsList() && !fd.IsMap():
			if p, ok := unknownPath(v.Message()); ok {
				path, found = append(p, string(fd.Name())), true
			}
		}
		return !found
	})
	return path, found
}

// Envelope is a decoded graft.web.v1.Envelope, for clients.
//
// Experimental: request decoders may change in a minor release.
type Envelope struct {
	Status, Msg, Code, RequestID, TraceID string
	Data                                  []byte
}

// DecodeEnvelope parses a protobuf response body.
//
// Experimental: request decoders may change in a minor release.
func DecodeEnvelope(b []byte) (Envelope, error) {
	var e Envelope
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return e, protowire.ParseError(n)
		}
		b = b[n:]
		if typ != protowire.BytesType {
			n = protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return e, protowire.ParseError(n)
			}
			b = b[n:]
			continue
		}
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return e, protowire.ParseError(n)
		}
		b = b[n:]
		switch num {
		case 1:
			e.Status = string(v)
		case 2:
			e.Msg = string(v)
		case 3:
			e.Code = string(v)
		case 4:
			e.RequestID = string(v)
		case 5:
			e.TraceID = string(v)
		case 6:
			e.Data = append([]byte(nil), v...)
		}
	}
	return e, nil
}

// Unpack decodes the data of a success envelope into m.
//
// Experimental: request decoders may change in a minor release.
func (e Envelope) Unpack(m proto.Message) error {
	if e.Status != web.StatusSuccess {
		return errors.New("protobuf: the envelope is a failure (" + e.Code + ")")
	}
	return proto.Unmarshal(e.Data, m)
}

// Failure decodes the data of a failure envelope: the violations or details
// as a google.protobuf.Value (nil when there are none).
//
// Experimental: request decoders may change in a minor release.
func (e Envelope) Failure() (*structpb.Value, error) {
	if len(e.Data) == 0 {
		return nil, nil
	}
	v := &structpb.Value{}
	return v, proto.Unmarshal(e.Data, v)
}
