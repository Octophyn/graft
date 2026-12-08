package rpc

import (
	"fmt"
	"sort"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/Octophyn/graft"
)

// Surface implements graft.SurfaceDescriber: every method, typed or from
// generated stubs, with its request and response messages described from
// their protobuf descriptors, for the API descriptor and Graft Docs.
//
// Experimental: the cross-protocol descriptor may change in a minor release.
func (s *Server) Surface() graft.Surface {
	s.mu.Lock()
	methods := make([]*methodInfo, 0, len(s.methods))
	for _, m := range s.methods {
		methods = append(methods, m)
	}
	s.mu.Unlock()
	sort.Slice(methods, func(i, j int) bool { return methods[i].full < methods[j].full })
	var out graft.Surface
	seen := map[string]bool{}
	ref := func(md protoreflect.MessageDescriptor) graft.TypeRef {
		if md == nil {
			return graft.TypeRef{}
		}
		name, shapes := protoShapes(md, goTypeOf(md))
		for _, sh := range shapes {
			if !seen[sh.Name] {
				seen[sh.Name] = true
				out.Shapes = append(out.Shapes, sh)
			}
		}
		if w := wellKnown(md.FullName()); w != "" {
			return graft.TypeRef{Shape: w}
		}
		return graft.TypeRef{Shape: name}
	}
	for _, m := range methods {
		in, outMsg := m.in, m.out
		if in == nil { // from generated stubs: the descriptor is in the global registry
			if d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(m.service)); err == nil {
				if sd, ok := d.(protoreflect.ServiceDescriptor); ok {
					if md := sd.Methods().ByName(protoreflect.Name(m.name)); md != nil {
						in, outMsg = md.Input(), md.Output()
					}
				}
			}
		}
		mi := graft.RPCMethodInfo{Service: m.service, Method: m.name, Stream: m.kind.String(), Summary: m.summary,
			Request: ref(in), Response: ref(outMsg), Public: m.public, Timeout: m.timeout, Errors: m.fails}
		if m.auth != nil {
			mi.Authenticated = true
			mi.Scopes, mi.ScopesAny, mi.Roles, mi.RolesAny, mi.Sources = m.auth.Scopes, m.auth.ScopesAny, m.auth.Roles, m.auth.RolesAny, m.auth.Sources
		}
		if t := m.tenant.String(); m.tenant != 0 {
			mi.Tenant = t
		}
		out.RPC = append(out.RPC, mi)
	}
	return out
}

func (k streamKind) String() string {
	switch k {
	case kindServerStream:
		return "server"
	case kindClientStream:
		return "client"
	case kindBidi:
		return "bidi"
	}
	return "unary"
}

// goTypeOf is the Go type generated for a message, when it is linked in.
func goTypeOf(md protoreflect.MessageDescriptor) string {
	mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName())
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%T", mt.Zero().Interface())
}
