package syswf

import (
	"fmt"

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
		// userData returns the parts of a message that hold user data: public API
		// messages, every payload in which is sealed. A message with none leaves
		// it nil, and its payload is left as it is.
		userData func(proto.Message) []proto.Message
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

// registeredMessages is messages for the registered types with the given full
// names, none of which holds user data. It panics on a name that is not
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

// payload seals or opens p, which a policy's workflow holds as a message of one
// of the known types, sealing only the user data inside it.
//
// A payload that is not a proto message, such as a time or an ID, is left as it
// is. One that names an unknown type is an error, so that a message that gained
// user data is never sent in the clear, and so is one that does not decode,
// which a message newer than this proxy knows would not.
func (known messages) payload(p Payload) error {
	meta := p.Payload.GetMetadata()
	codec, ok := codecs[string(meta[metadataEncoding])]
	if !ok {
		// Opening still opens it, for a payload a peer sealed whole.
		return leaveAsIs(p)
	}

	name := string(meta[metadataMessageType])
	msg, ok := known[name]
	if !ok {
		return fmt.Errorf("unknown message type %q", name)
	}

	if msg.userData == nil {
		return nil
	}

	m := msg.new()
	if err := codec.unmarshal(p.Payload.GetData(), m); err != nil {
		return fmt.Errorf("decode %q: %w", name, err)
	}

	for _, data := range msg.userData(m) {
		if data == nil || !data.ProtoReflect().IsValid() {
			continue
		}
		if err := p.Visit(data); err != nil {
			return err
		}
	}

	data, err := codec.marshal(m)
	if err != nil {
		return fmt.Errorf("encode %q: %w", name, err)
	}

	p.Payload.Data = data
	return nil
}
