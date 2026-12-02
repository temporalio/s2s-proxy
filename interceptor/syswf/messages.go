package syswf

import (
	"fmt"
	"strings"
	"sync"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	metadataEncoding    = "encoding"
	metadataMessageType = "messageType"
)

type (
	// messages is every message type a policy knows its workflow's payloads to
	// hold, by the name a payload carries. A payload naming any other is an
	// error.
	messages map[string]message

	// message is a message type a system workflow's payload may hold.
	message struct {
		new func() proto.Message
		// readable lists, by dotted field path, what of the message its worker
		// decodes. Everything else the message holds is sealed.
		readable []string
	}
)

// codecs are the encodings a payload holds a message in.
var codecs = map[string]struct {
	unmarshal func([]byte, proto.Message) error
	marshal   func(proto.Message) ([]byte, error)
}{
	"json/protobuf":   {protojson.Unmarshal, protojson.Marshal},
	"binary/protobuf": {proto.Unmarshal, proto.Marshal},
}

// payloadsWrapperName is a bare Payloads, which the SDK wraps the value of a MutableSideEffect marker in. A
// worker decodes its own side effects on every replay, and none of what is in them came from the user, so
// none of it is sealed. Every policy lists it.
const payloadsWrapperName = "temporal.api.common.v1.Payloads"

var payloadsWrapper = message{
	new:      func() proto.Message { return &common.Payloads{} },
	readable: []string{"payloads"},
}

// registeredMessages is messages for the registered types with the given full
// names, all of which are sealed in full. It panics on a name that is not
// registered, which the policy's tests would find.
func registeredMessages(names ...string) messages {
	known := make(messages, len(names))
	for _, name := range names {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
		if err != nil {
			panic(fmt.Sprintf("syswf: %v", err))
		}
		known[name] = message{new: func() proto.Message { return mt.New().Interface() }}
	}

	return known
}

var (
	payloadNames = map[protoreflect.FullName]bool{
		(&common.Payload{}).ProtoReflect().Descriptor().FullName():  true,
		(&common.Payloads{}).ProtoReflect().Descriptor().FullName(): true,
		(&failure.Failure{}).ProtoReflect().Descriptor().FullName(): true,
		(&anypb.Any{}).ProtoReflect().Descriptor().FullName():       true,
	}

	holdsMemo sync.Map
)

// holdsData reports whether a message of type md can hold a payload or a failure,
// directly or through any field. An Any counts, since it can hold anything. A
// message that cannot has nothing to seal.
func holdsData(md protoreflect.MessageDescriptor) bool {
	return holdsDataVisiting(md, map[protoreflect.FullName]bool{})
}

func holdsDataVisiting(md protoreflect.MessageDescriptor, visiting map[protoreflect.FullName]bool) bool {
	name := md.FullName()
	if payloadNames[name] {
		return true
	}
	if known, ok := holdsMemo.Load(name); ok {
		return known.(bool)
	}
	if visiting[name] {
		// A cycle adds nothing the first visit has not already found.
		return false
	}
	visiting[name] = true

	found := false
	fields := md.Fields()
	for i := 0; i < fields.Len() && !found; i++ {
		fd := fields.Get(i)
		if fd.IsMap() {
			fd = fd.MapValue()
		}
		if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
			found = holdsDataVisiting(fd.Message(), visiting)
		}
	}

	delete(visiting, name)
	if found || len(visiting) == 0 {
		// A negative answer reached inside a cycle may be wrong, so only a complete walk is kept.
		holdsMemo.Store(name, found)
	}
	return found
}

// withReadableDetached runs fn with the fields at the given dotted paths taken out
// of m, so that sealing m leaves them alone, and puts them back afterwards.
func withReadableDetached(m proto.Message, paths []string, fn func() error) error {
	var restore []func()
	defer func() {
		for i := len(restore) - 1; i >= 0; i-- {
			restore[i]()
		}
	}()

	for _, path := range paths {
		r, err := detach(m.ProtoReflect(), path)
		if err != nil {
			return err
		}
		if r != nil {
			restore = append(restore, r)
		}
	}

	return fn()
}

// detach clears the field at the dotted path under m and returns what puts it back,
// or nil when it was not set.
func detach(m protoreflect.Message, path string) (func(), error) {
	parts := strings.Split(path, ".")
	for i, part := range parts {
		fd := m.Descriptor().Fields().ByName(protoreflect.Name(part))
		if fd == nil {
			return nil, fmt.Errorf("readable path %q: %s has no field %q", path, m.Descriptor().FullName(), part)
		}
		if !m.Has(fd) {
			return nil, nil
		}

		if i == len(parts)-1 {
			// Clearing a list or a map empties what Get returned, so what is put back is a copy.
			held := m.Get(fd)
			switch {
			case fd.IsList():
				copied := m.NewField(fd).List()
				for j := 0; j < held.List().Len(); j++ {
					copied.Append(held.List().Get(j))
				}
				held = protoreflect.ValueOfList(copied)
			case fd.IsMap():
				copied := m.NewField(fd).Map()
				held.Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
					copied.Set(k, v)
					return true
				})
				held = protoreflect.ValueOfMap(copied)
			}

			m.Clear(fd)
			return func() { m.Set(fd, held) }, nil
		}

		if fd.Kind() != protoreflect.MessageKind || fd.IsList() || fd.IsMap() {
			return nil, fmt.Errorf("readable path %q: %s is not a message field", path, fd.FullName())
		}
		m = m.Mutable(fd).Message()
	}

	return nil, nil
}

// keyOf returns the key under which payload sits in a map field of parent, or "".
func keyOf(parent proto.Message, payload *common.Payload) string {
	var key string

	parent.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if !fd.IsMap() || fd.MapValue().Kind() != protoreflect.MessageKind {
			return true
		}

		v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
			switch held := mv.Message().Interface().(type) {
			case *common.Payload:
				if held == payload {
					key = k.String()
				}
			case *common.Payloads:
				for _, p := range held.GetPayloads() {
					if p == payload {
						key = k.String()
					}
				}
			}
			return key == ""
		})

		return key == ""
	})

	return key
}
