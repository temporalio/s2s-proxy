package syswf

import (
	"fmt"

	"go.temporal.io/api/common/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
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
		// readable is set when the worker decodes the message itself, so none of it is sealed.
		readable bool
	}
)

// codecs are the encodings a payload holds a message in.
var codecs = map[string]struct {
	unmarshal func([]byte, proto.Message) error
	marshal   func(proto.Message) ([]byte, error)
}{
	"json/protobuf":   {protojson.Unmarshal, protojson.Marshal},
	"binary/protobuf": {proto.Unmarshal, proto.MarshalOptions{Deterministic: true}.Marshal},
}

// payloadsWrapperName is a bare Payloads, which the SDK wraps the value of a MutableSideEffect marker in. A
// worker decodes its own side effects on every replay, and none of what is in them came from the user, so
// none of it is sealed. Every policy lists it.
const payloadsWrapperName = "temporal.api.common.v1.Payloads"

var payloadsWrapper = message{
	new:      func() proto.Message { return &common.Payloads{} },
	readable: true,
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
