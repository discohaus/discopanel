package protometa

import (
	"strings"
	"sync"

	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func valueDesc(e protoreflect.Enum) protoreflect.EnumValueDescriptor {
	return e.Descriptor().Values().ByNumber(e.Number())
}

// Returns LoaderMeta annotation for an enum value
func Loader(e protoreflect.Enum) *optionsv1.LoaderMeta {
	if vd := valueDesc(e); vd != nil {
		if m, ok := proto.GetExtension(vd.Options(), optionsv1.E_Loader).(*optionsv1.LoaderMeta); ok && m != nil {
			return m
		}
	}
	return &optionsv1.LoaderMeta{}
}

// Returns the scope resource type annotated on r
func ScopeSource(r optionsv1.ResourceType) optionsv1.ResourceType {
	if vd := valueDesc(r); vd != nil {
		if s, ok := proto.GetExtension(vd.Options(), optionsv1.E_ScopeSource).(optionsv1.ResourceType); ok {
			return s
		}
	}
	return optionsv1.ResourceType_RESOURCE_TYPE_UNSPECIFIED
}

// Returns all non-zero enum values in declaration order
func Values[E interface {
	protoreflect.Enum
	~int32
}]() []E {
	var zero E
	vals := zero.Descriptor().Values()
	out := make([]E, 0, vals.Len())
	for i := range vals.Len() {
		if n := vals.Get(i).Number(); n != 0 {
			out = append(out, E(n))
		}
	}
	return out
}

// Returns PropCategories annotated on a protobuf message
func Categories(md protoreflect.MessageDescriptor) []*optionsv1.PropCategory {
	pc, ok := proto.GetExtension(md.Options(), optionsv1.E_PropCategories).(*optionsv1.PropCategories)
	if !ok || pc == nil {
		return nil
	}
	return pc.Categories
}

var (
	permMu    sync.RWMutex
	permCache = map[string]*optionsv1.RpcPerm{}
)

// Returns cached RPC permission annotation for a Connect procedure
func Perm(procedure string) *optionsv1.RpcPerm {
	permMu.RLock()
	p, ok := permCache[procedure]
	permMu.RUnlock()
	if ok {
		return p
	}
	p = lookupPerm(procedure)
	permMu.Lock()
	permCache[procedure] = p
	permMu.Unlock()
	return p
}

// Looks up the RPC permission annotation from global descriptors
func lookupPerm(procedure string) *optionsv1.RpcPerm {
	svc, method, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok {
		return nil
	}
	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(svc))
	if err != nil {
		return nil
	}
	sd, ok := desc.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}
	md := sd.Methods().ByName(protoreflect.Name(method))
	if md == nil {
		return nil
	}
	if p, ok := proto.GetExtension(md.Options(), optionsv1.E_Perm).(*optionsv1.RpcPerm); ok && p != nil {
		return p
	}
	return nil
}

// Visits every annotated RPC permission in registered proto files
func RangePerms(fn func(*optionsv1.RpcPerm)) {
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		svcs := fd.Services()
		for i := range svcs.Len() {
			methods := svcs.Get(i).Methods()
			for j := range methods.Len() {
				if p, ok := proto.GetExtension(methods.Get(j).Options(), optionsv1.E_Perm).(*optionsv1.RpcPerm); ok && p != nil {
					fn(p)
				}
			}
		}
		return true
	})
}
