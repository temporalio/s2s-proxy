package syswf

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// maxFillDepth bounds how deep a message is filled, which stops a recursive one.
const maxFillDepth = 6

// filler fills every payload and failure a message can reach with a unique canary, so that what a policy
// leaves readable can be found afterwards. It is driven by the message's descriptor, so a field added
// to the server's proto is filled without anyone listing it.
type filler struct {
	n int
	// round picks which member of each oneof is filled, so that successive rounds cover them all.
	round int
}

func (f *filler) canary() string {
	f.n++
	return fmt.Sprintf("CANARY-%04d", f.n)
}

func (f *filler) payload() *common.Payload {
	return &common.Payload{
		Metadata: map[string][]byte{metadataEncoding: []byte("json/plain")},
		Data:     []byte(`"` + f.canary() + `"`),
	}
}

func (f *filler) fill(m protoreflect.Message, depth int) {
	if depth > maxFillDepth {
		return
	}

	switch m.Interface().(type) {
	case *common.Payload:
		proto.Merge(m.Interface(), f.payload())
		return
	case *common.Payloads:
		proto.Merge(m.Interface(), &common.Payloads{Payloads: []*common.Payload{f.payload()}})
		return
	case *failure.Failure:
		proto.Merge(m.Interface(), &failure.Failure{
			Message:    f.canary(),
			StackTrace: f.canary(),
			Cause:      &failure.Failure{Message: f.canary()},
			FailureInfo: &failure.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failure.ApplicationFailureInfo{
				Details: &common.Payloads{Payloads: []*common.Payload{f.payload()}},
			}},
		})
		return
	case *common.SearchAttributes:
		// Search attributes stay readable on every workflow, since the server indexes them.
		return
	}

	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)

		if oneof := fd.ContainingOneof(); oneof != nil && !oneof.IsSynthetic() {
			members := oneof.Fields()
			if members.Get(f.round%members.Len()) != fd {
				continue
			}
		}

		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() != protoreflect.MessageKind || fd.MapKey().Kind() != protoreflect.StringKind {
				continue
			}
			value := m.Mutable(fd).Map().NewValue()
			f.fill(value.Message(), depth+1)
			m.Mutable(fd).Map().Set(protoreflect.ValueOfString("k").MapKey(), value)
		case fd.IsList():
			if fd.Kind() != protoreflect.MessageKind {
				continue
			}
			element := m.Mutable(fd).List().NewElement()
			f.fill(element.Message(), depth+1)
			m.Mutable(fd).List().Append(element)
		case fd.Kind() == protoreflect.MessageKind:
			f.fill(m.Mutable(fd).Message(), depth+1)
		}
	}
}

// canaries lists the canaries every message's fill produced, by finding them in its wire form.
func canaries(t *testing.T, m proto.Message) []string {
	t.Helper()

	data, err := proto.Marshal(m)
	require.NoError(t, err)

	var found []string
	text := string(data)
	for {
		i := strings.Index(text, "CANARY-")
		if i < 0 {
			return found
		}
		found = append(found, text[i:i+11])
		text = text[i+11:]
	}
}

// Everything a policy's messages can hold is sealed, bar what each lists as readable. The judge is the
// wire form of the message, which no walker is involved in: a canary that is still in it is a leak.
// A field that is not listed is sealed whether or not anyone knew it was there, so a server upgrade that
// adds one cannot leave customer data in the clear.
func TestPoliciesSealEveryPayloadAndFailureButTheReadableOnes(t *testing.T) {
	for _, p := range policies {
		if p.Messages == nil {
			continue
		}

		for name, msg := range p.Messages {
			if !holdsData(msg.new().ProtoReflect().Descriptor()) {
				continue
			}

			t.Run(p.Name+"/"+name, func(t *testing.T) {
				var covered int
				for round := 0; round < 4; round++ {
					f := &filler{round: round}
					m := msg.new()
					f.fill(m.ProtoReflect(), 0)

					all := canaries(t, m)
					if len(all) == 0 {
						continue
					}
					covered += len(all)

					// What the message lists as readable is allowed to stay.
					readable := proto.Clone(m)
					for _, path := range msg.readable {
						_, err := detach(readable.ProtoReflect(), path)
						require.NoError(t, err)
					}

					wire := protoPayload(t, "binary/protobuf", name, m)
					require.NoError(t, p.Payload(Payload{Payload: wire, Sealer: stubSealer(false, nil)}))

					after := msg.new()
					require.NoError(t, codecs["binary/protobuf"].unmarshal(wire.GetData(), after))

					for _, canary := range all {
						if !contains(t, readable, canary) {
							// It was in a readable part, which stays as it is.
							continue
						}
						require.NotContains(t, canaries(t, after), canary, "round %d: %s of %s is still readable, and nothing lists it as readable", round, canary, name)
					}
				}
				require.NotZero(t, covered, "the fill reached no payload or failure in %s, so this proved nothing", name)
			})
		}
	}
}
