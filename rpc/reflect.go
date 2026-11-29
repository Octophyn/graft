package rpc

import (
	"sort"
	"strings"

	"google.golang.org/grpc/reflection"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	reflectionv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// registerReflection serves gRPC server reflection, so grpcurl and similar tools
// can list services, describe methods and call them without .proto files.
// Typed services have no .proto of their own, so a descriptor is synthesised for
// each from the message types of its methods.
func (s *Server) registerReflection() {
	s.buildDescriptors()
	opts := reflection.ServerOptions{Services: s.gs, DescriptorResolver: composite{s.own}, ExtensionResolver: protoregistry.GlobalTypes}
	reflectionv1.RegisterServerReflectionServer(s.gs, reflection.NewServerV1(opts))
	reflectionv1alpha.RegisterServerReflectionServer(s.gs, reflection.NewServer(opts))
}

// composite resolves descriptors from the synthesised files first, then from
// every compiled-in protobuf file.
type composite struct{ own *protoregistry.Files }

func (c composite) FindFileByPath(p string) (protoreflect.FileDescriptor, error) {
	if fd, err := c.own.FindFileByPath(p); err == nil {
		return fd, nil
	}
	return protoregistry.GlobalFiles.FindFileByPath(p)
}

func (c composite) FindDescriptorByName(n protoreflect.FullName) (protoreflect.Descriptor, error) {
	if d, err := c.own.FindDescriptorByName(n); err == nil {
		return d, nil
	}
	return protoregistry.GlobalFiles.FindDescriptorByName(n)
}

func (s *Server) buildDescriptors() {
	for _, name := range s.order {
		sv := s.services[name]
		if len(sv.methods) == 0 {
			continue
		}
		pkg, svc := name[:strings.LastIndex(name, ".")], name[strings.LastIndex(name, ".")+1:]
		deps := map[string]bool{}
		desc := &descriptorpb.ServiceDescriptorProto{Name: proto.String(svc)}
		for _, m := range sv.methods {
			deps[m.in.ParentFile().Path()] = true
			deps[m.out.ParentFile().Path()] = true
			desc.Method = append(desc.Method, &descriptorpb.MethodDescriptorProto{
				Name:            proto.String(m.name),
				InputType:       proto.String("." + string(m.in.FullName())),
				OutputType:      proto.String("." + string(m.out.FullName())),
				ClientStreaming: proto.Bool(m.kind == kindClientStream || m.kind == kindBidi),
				ServerStreaming: proto.Bool(m.kind == kindServerStream || m.kind == kindBidi),
			})
		}
		depList := make([]string, 0, len(deps))
		for d := range deps {
			depList = append(depList, d)
		}
		sort.Strings(depList)
		fdp := &descriptorpb.FileDescriptorProto{
			Name: proto.String("graft/" + name + ".proto"), Package: proto.String(pkg), Syntax: proto.String("proto3"),
			Dependency: depList, Service: []*descriptorpb.ServiceDescriptorProto{desc},
		}
		fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
		if err == nil {
			err = s.own.RegisterFile(fd)
		}
		if err != nil {
			s.log.Warn("grpc reflection cannot describe a service", "service", name, "error", err)
		}
	}
}
