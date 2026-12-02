package syswf

import (
	"fmt"
	"strings"

	"go.temporal.io/api/common/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	metadataEncoding    = "encoding"
	metadataMessageType = "messageType"
	encodingJSON        = "json/protobuf"
	encodingBinary      = "binary/protobuf"
)

type (
	// message is a message type a system workflow's payload may hold.
	message struct {
		new func() proto.Message
		// userData returns the parts of a message that hold user data, which are
		// sealed. A message with none leaves it nil, and its payload is left as
		// it is.
		userData func(proto.Message) []*common.Payloads
	}

	// messages is every message type a policy knows its workflow's payloads to
	// hold, found by the name a payload carries. A name it does not list is
	// unknown, and its payload is an error.
	messages func(name string) (message, bool)
)

// messageTable is messages for a fixed set of types.
func messageTable(table map[string]message) messages {
	return func(name string) (message, bool) {
		m, ok := table[name]
		return m, ok
	}
}

// messagePackages is messages for every type in the given proto packages, none
// of which holds user data.
func messagePackages(packages ...string) messages {
	return func(name string) (message, bool) {
		for _, pkg := range packages {
			if !strings.HasPrefix(name, pkg+".") || strings.Contains(strings.TrimPrefix(name, pkg+"."), ".") {
				continue
			}

			mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
			if err != nil {
				return message{}, false
			}

			return message{new: func() proto.Message { return mt.New().Interface() }}, true
		}

		return message{}, false
	}
}

// payload seals or opens p, which a policy's workflow holds as a message of
// one of the known types, sealing only the user data inside it.
//
// A payload that is not a proto message, such as a time or an ID, is left
// as it is. One that names a type outside known is an error, so that a message
// that gained user data is never sent in the clear, and so is one that does not
// decode, which a message newer than this proxy knows would not.
func (known messages) payload(who string, p Payload) error {
	encoding := string(p.Payload.GetMetadata()[metadataEncoding])
	if encoding != encodingJSON && encoding != encodingBinary {
		// Opening still opens it, for a payload a peer sealed whole.
		return leaveAsIs(p)
	}

	name := string(p.Payload.GetMetadata()[metadataMessageType])
	msg, ok := known(name)
	if !ok {
		return fmt.Errorf("%s payload holds an unknown message type %q", who, name)
	}

	if msg.userData == nil {
		return nil
	}

	m := msg.new()
	if err := unmarshal(encoding, p.Payload.GetData(), m); err != nil {
		return fmt.Errorf("decode %s payload %q: %w", who, name, err)
	}

	for _, data := range msg.userData(m) {
		if data == nil {
			continue
		}
		if err := p.Visit(data); err != nil {
			return err
		}
	}

	data, err := marshal(encoding, m)
	if err != nil {
		return fmt.Errorf("encode %s payload %q: %w", who, name, err)
	}

	p.Payload.Data = data
	return nil
}

func unmarshal(encoding string, data []byte, m proto.Message) error {
	if encoding == encodingJSON {
		return protojson.Unmarshal(data, m)
	}

	return proto.Unmarshal(data, m)
}

func marshal(encoding string, m proto.Message) ([]byte, error) {
	if encoding == encodingJSON {
		return protojson.Marshal(m)
	}

	return proto.Marshal(m)
}
