package syswf

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/payload"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

var encodings = []string{"json/protobuf", "binary/protobuf"}

// Every registered policy gets the same fail-closed checks, so a new one is held
// to them without its test file having to repeat them.
func TestPolicies(t *testing.T) {
	names := map[string]bool{}
	for _, p := range policies {
		t.Run(p.Name, func(t *testing.T) {
			require.NotEmpty(t, p.Name)
			require.NotEmpty(t, p.Prefix, "an empty prefix claims every workflow")
			require.False(t, names[p.Name], "policy names must be unique")
			names[p.Name] = true

			requirePolicyFailsClosed(t, p)
		})
	}
}

func protoPayload(t *testing.T, encoding, name string, m proto.Message) *common.Payload {
	t.Helper()

	data, err := codecs[encoding].marshal(m)
	require.NoError(t, err)

	return &common.Payload{
		Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte(name)},
		Data:     data,
	}
}

func requirePolicyFailsClosed(t *testing.T, p *Policy) {
	t.Helper()

	t.Run("claims its own workflows, and no earlier policy does", func(t *testing.T) {
		namespace := p.Namespace
		if namespace == "" {
			namespace = "ns"
		}

		got, err := For(ExecutionInfo{NamespaceID: namespace, WorkflowID: p.Prefix + "id"})
		require.NoError(t, err)
		require.NotNil(t, got)
		require.True(t, got == p, "claimed by %q first", got.Name)
	})

	if p.Messages == nil {
		t.Run("everything is left as it is, and opened", func(t *testing.T) {
			for _, plain := range []*common.Payload{
				payload.EncodeString("value"),
				{Metadata: map[string][]byte{metadataEncoding: []byte("binary/protobuf"), metadataMessageType: []byte("some.Message")}, Data: []byte("data")},
			} {
				var calls int
				want := string(plain.GetData())

				require.NoError(t, p.Payload(Payload{Payload: plain, Sealer: stubSealer(false, &calls)}))
				require.Zero(t, calls)
				require.Equal(t, want, string(plain.GetData()))

				require.NoError(t, p.Payload(Payload{Payload: proto.Clone(plain).(*common.Payload), Sealer: stubSealer(true, &calls)}))
				require.Equal(t, 1, calls, "a payload a peer sealed whole still opens")
			}
		})
		return
	}

	t.Run("a plain value is sealed, and opened, unless a position says its worker reads it", func(t *testing.T) {
		var calls int
		plain := payload.EncodeString("value")
		require.NoError(t, p.Payload(Payload{Payload: plain, Sealer: stubSealer(false, &calls)}))
		require.Equal(t, 1, calls)
		require.True(t, sealedPayload(plain), "nothing named it readable, so it is sealed")

		require.NoError(t, p.Payload(Payload{Payload: payload.EncodeString("value"), Sealer: stubSealer(true, &calls)}))
		require.Equal(t, 2, calls)
	})

	t.Run("an unknown message type is an error", func(t *testing.T) {
		for _, encoding := range encodings {
			for _, name := range []string{"some.Unknown", ""} {
				unknown := &common.Payload{
					Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte(name)},
					Data:     []byte("{}"),
				}
				require.Error(t, p.Payload(Payload{Payload: unknown, Sealer: stubSealer(false, nil)}), "%s %q", encoding, name)
			}
		}
	})

	for name, msg := range p.Messages {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, protoreflect.FullName(name), msg.new().ProtoReflect().Descriptor().FullName(), "the table key must be the message's name")

			for _, path := range msg.readable {
				_, err := detach(msg.new().ProtoReflect(), path)
				require.NoError(t, err, "a readable path has to name a field")
			}

			for _, encoding := range encodings {
				empty := protoPayload(t, encoding, name, msg.new())
				want := string(empty.GetData())

				require.NoError(t, p.Payload(Payload{Payload: empty, Sealer: stubSealer(false, nil)}))
				require.Equal(t, want, string(empty.GetData()), "%s: nothing in it to seal, so nothing changes", encoding)

				if holdsData(msg.new().ProtoReflect().Descriptor()) {
					garbage := &common.Payload{
						Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte(name)},
						Data:     []byte{0xff, 0xff, 0xff},
					}
					require.Error(t, p.Payload(Payload{Payload: garbage, Sealer: stubSealer(false, nil)}), "%s: a payload that does not decode is an error", encoding)
				}
			}
		})
	}

	for _, r := range p.Readable {
		t.Run("readable "+string(r.Parent), func(t *testing.T) {
			require.NotEmpty(t, r.Why, "a readable position has to say what reads it")
			_, err := protoregistry.GlobalTypes.FindMessageByName(r.Parent)
			require.NoError(t, err, "a readable position has to name a message")
		})
	}
}

// opaqueFields collects the bytes and Any fields reachable in md. The walk cannot look inside either, so a
// message that holds one could hold user data it never sealed.
func opaqueFields(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool, found map[protoreflect.FullName]bool) {
	if seen[md.FullName()] || payloadNames[md.FullName()] && md.FullName() != "google.protobuf.Any" {
		return
	}
	seen[md.FullName()] = true

	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if fd.IsMap() {
			fd = fd.MapValue()
		}

		switch {
		case fd.Kind() == protoreflect.BytesKind:
			found[fields.Get(i).FullName()] = true
		case fd.Kind() == protoreflect.MessageKind && fd.Message().FullName() == "google.protobuf.Any":
			found[fields.Get(i).FullName()] = true
		case fd.Kind() == protoreflect.MessageKind:
			opaqueFields(fd.Message(), seen, found)
		}
	}
}

// A message a policy accepts may not hold a bytes or Any field that nobody classified. Such a field can carry
// a serialized payload the walk cannot see, and the build says so rather than leaving it for a replay to find.
// Each one a policy's workflow really has is listed, with why it holds no user data.
func TestPolicyMessagesHoldNoUnclassifiedOpaqueField(t *testing.T) {
	for _, p := range policies {
		var unlisted []string
		for name, msg := range p.Messages {
			found := map[protoreflect.FullName]bool{}
			opaqueFields(msg.new().ProtoReflect().Descriptor(), map[protoreflect.FullName]bool{}, found)

			for field := range found {
				if _, listed := p.Opaque[field]; !listed {
					unlisted = append(unlisted, string(field)+" (in "+name+")")
				}
			}
		}
		sort.Strings(unlisted)
		require.Empty(t, unlisted, "%s accepts messages with bytes or Any fields no one has classified. Say in its Opaque why each holds no user data, or seal it", p.Name)

		for field, why := range p.Opaque {
			require.NotEmpty(t, why, "%s: %s needs a reason", p.Name, field)
		}
	}
}
