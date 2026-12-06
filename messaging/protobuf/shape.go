package protobuf

import (
	"reflect"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Octophyn/graft"
)

// DescribeShape implements messaging.ShapeDescriber: the message is described
// from its protobuf descriptor, not from the generated Go struct.
func (codec[T]) DescribeShape() (string, []graft.TypeShape) {
	var zero T
	t := reflect.TypeFor[T]()
	return protoShapes(zero.ProtoReflect().Descriptor(), t.String())
}

// protoShapes describes a protobuf message and every message it uses as
// graft.TypeShapes, named by their full protobuf names. Fields are named as
// in protobuf's JSON mapping; well-known types are scalars.
func protoShapes(md protoreflect.MessageDescriptor, goType string) (string, []graft.TypeShape) {
	var out []graft.TypeShape
	seen := map[protoreflect.FullName]bool{}
	var walk func(md protoreflect.MessageDescriptor, goType string)
	walk = func(md protoreflect.MessageDescriptor, goType string) {
		if seen[md.FullName()] || wellKnown(md.FullName()) != "" {
			return
		}
		seen[md.FullName()] = true
		sh := graft.TypeShape{Name: string(md.FullName()), Go: goType, Doc: protoDoc(md)}
		fields := md.Fields()
		for i := range fields.Len() {
			f := fields.Get(i)
			sf := graft.ShapeField{Name: f.JSONName(), List: f.IsList(), Optional: f.HasPresence() && f.Message() == nil, Doc: protoDoc(f)}
			sf.Type = protoFieldType(f, walk)
			if f.Enum() != nil {
				vals := f.Enum().Values()
				for j := range vals.Len() {
					sf.Enum = append(sf.Enum, string(vals.Get(j).Name()))
				}
			}
			if f.Message() != nil && !f.IsMap() {
				sf.Optional = true // a message field may be absent
			}
			sh.Fields = append(sh.Fields, sf)
		}
		out = append(out, sh)
	}
	walk(md, goType)
	return string(md.FullName()), out
}

func protoFieldType(f protoreflect.FieldDescriptor, walk func(protoreflect.MessageDescriptor, string)) string {
	if f.IsMap() {
		return "map[" + protoScalar(f.MapKey(), walk) + "]" + protoScalar(f.MapValue(), walk)
	}
	return protoScalar(f, walk)
}

func protoScalar(f protoreflect.FieldDescriptor, walk func(protoreflect.MessageDescriptor, string)) string {
	switch f.Kind() {
	case protoreflect.BoolKind:
		return "bool"
	case protoreflect.StringKind:
		return "string"
	case protoreflect.BytesKind:
		return "bytes"
	case protoreflect.EnumKind:
		return "string"
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return "int32"
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return "uint32"
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return "int64"
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "uint64"
	case protoreflect.FloatKind:
		return "float32"
	case protoreflect.DoubleKind:
		return "float64"
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if w := wellKnown(f.Message().FullName()); w != "" {
			return w
		}
		walk(f.Message(), "")
		return string(f.Message().FullName())
	}
	return "any"
}

// wellKnown maps the well-known types to the descriptor's scalars.
func wellKnown(n protoreflect.FullName) string {
	switch n {
	case "google.protobuf.Timestamp":
		return "time"
	case "google.protobuf.Duration":
		return "duration"
	case "google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.Any":
		return "any"
	case "google.protobuf.StringValue":
		return "string"
	case "google.protobuf.BoolValue":
		return "bool"
	case "google.protobuf.Int64Value":
		return "int64"
	case "google.protobuf.Int32Value":
		return "int32"
	case "google.protobuf.DoubleValue":
		return "float64"
	case "google.protobuf.BytesValue":
		return "bytes"
	}
	return ""
}

// protoDoc is the leading comment of a declaration, when the descriptor
// carries source info.
func protoDoc(d protoreflect.Descriptor) string {
	loc := d.ParentFile().SourceLocations().ByDescriptor(d)
	return strings.TrimSpace(loc.LeadingComments)
}
