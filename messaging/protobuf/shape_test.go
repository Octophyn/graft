package protobuf

import (
	"testing"

	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A protobuf message is described from its descriptor: JSON field names,
// repeated fields, enums, nested messages, well-known types as scalars.
func TestDescribeShape(t *testing.T) {
	name, shapes := Codec[*descriptorpb.FieldDescriptorProto]().(codec[*descriptorpb.FieldDescriptorProto]).DescribeShape()
	if name != "google.protobuf.FieldDescriptorProto" {
		t.Fatalf("name %q", name)
	}
	byName := map[string]int{}
	for i, s := range shapes {
		byName[s.Name] = i
	}
	f := shapes[byName[name]]
	if f.Go != "*descriptorpb.FieldDescriptorProto" {
		t.Errorf("go type %q", f.Go)
	}
	fields := map[string]int{}
	for i, x := range f.Fields {
		fields[x.Name] = i
	}
	label := f.Fields[fields["label"]]
	if label.Type != "string" || len(label.Enum) == 0 || !label.Optional {
		t.Errorf("an enum is a string with its values; proto2 fields have presence: %+v", label)
	}
	if jn := f.Fields[fields["jsonName"]]; jn.Type != "string" {
		t.Errorf("fields use protobuf's JSON names: %+v", f.Fields)
	}
	opts := f.Fields[fields["options"]]
	if opts.Type != "google.protobuf.FieldOptions" || !opts.Optional {
		t.Errorf("a message field refers to its shape: %+v", opts)
	}
	if _, ok := byName["google.protobuf.FieldOptions"]; !ok {
		t.Error("nested messages are described too")
	}

	_, ts := Codec[*timestamppb.Timestamp]().(codec[*timestamppb.Timestamp]).DescribeShape()
	if len(ts) != 0 {
		t.Errorf("a well-known type is a scalar, not a shape: %+v", ts)
	}
}
