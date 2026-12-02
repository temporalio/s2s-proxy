package syswf

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/server/common/payload"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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

// visits counts the payloads a policy hands to the encryptor to seal or open.
type visits struct{ n int }

func (v *visits) visit(proto.Message) error {
	v.n++
	return nil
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

	t.Run("a plain value is not sealed, and is opened", func(t *testing.T) {
		v := &visits{}
		plain := payload.EncodeString("value")
		require.NoError(t, p.Payload(Payload{Payload: plain, Visit: v.visit}))
		require.Zero(t, v.n)
		require.Equal(t, payload.EncodeString("value").GetData(), plain.GetData())

		require.NoError(t, p.Payload(Payload{Open: true, Payload: payload.EncodeString("value"), Visit: v.visit}))
		require.Equal(t, 1, v.n, "a payload a peer sealed whole still opens")
	})

	if p.Messages == nil {
		t.Run("every payload is left as it is", func(t *testing.T) {
			for _, encoding := range encodings {
				v := &visits{}
				unknown := &common.Payload{
					Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte("some.Message")},
					Data:     []byte("data"),
				}

				require.NoError(t, p.Payload(Payload{Payload: unknown, Visit: v.visit}))
				require.Zero(t, v.n)
				require.Equal(t, []byte("data"), unknown.GetData())
			}
		})
		return
	}

	t.Run("an unknown message type is an error", func(t *testing.T) {
		for _, encoding := range encodings {
			for _, name := range []string{"some.Unknown", ""} {
				unknown := &common.Payload{
					Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte(name)},
					Data:     []byte("{}"),
				}
				require.Error(t, p.Payload(Payload{Payload: unknown, Visit: (&visits{}).visit}), "%s %q", encoding, name)
			}
		}
	})

	for name, msg := range p.Messages {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, protoreflect.FullName(name), msg.new().ProtoReflect().Descriptor().FullName(), "the table key must be the message's name")

			for _, encoding := range encodings {
				empty := protoPayload(t, encoding, name, msg.new())
				want := string(empty.GetData())
				v := &visits{}

				require.NoError(t, p.Payload(Payload{Payload: empty, Visit: v.visit}))
				if msg.userData == nil {
					require.Equal(t, want, string(empty.GetData()), "%s: nothing to seal, so nothing changes", encoding)
					require.Zero(t, v.n)
				}

				if msg.userData != nil {
					garbage := &common.Payload{
						Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte(name)},
						Data:     []byte{0xff, 0xff, 0xff},
					}
					require.Error(t, p.Payload(Payload{Payload: garbage, Visit: v.visit}), "%s: a payload that does not decode is an error", encoding)
				}
			}
		})
	}
}

// requireOnlyUserDataChanges seals a payload holding m, a message of the policy's
// table, and requires that nothing but its user data changed. The system worker
// cannot open a sealed payload, so whatever it reads has to come through as it
// was. m must set the fields the workflow reads, so that this means something.
func requireOnlyUserDataChanges(t *testing.T, p *Policy, name string, m proto.Message) {
	t.Helper()

	msg, ok := p.Messages[name]
	require.True(t, ok, name)
	require.NotNil(t, msg.userData, "%s holds no user data", name)

	for _, encoding := range encodings {
		t.Run(encoding, func(t *testing.T) {
			sealed := protoPayload(t, encoding, name, m)
			require.NoError(t, p.Payload(Payload{Payload: sealed, Visit: mark}))

			before, after := msg.new(), msg.new()
			require.NoError(t, codecs[encoding].unmarshal(protoPayload(t, encoding, name, m).GetData(), before))
			require.NoError(t, codecs[encoding].unmarshal(sealed.GetData(), after))
			require.False(t, proto.Equal(before, after), "the user data was sealed")

			for _, side := range []proto.Message{before, after} {
				for _, data := range msg.userData(side) {
					if data != nil && data.ProtoReflect().IsValid() {
						proto.Reset(data)
					}
				}
			}
			require.True(t, proto.Equal(before, after), "something other than user data changed:\nbefore %v\nafter  %v", before, after)
		})
	}
}

// mark is a Visit that stamps every payload it reaches, standing in for sealing.
func mark(m proto.Message) error {
	return proxy.VisitPayloads(context.Background(), m, proxy.VisitPayloadsOptions{
		Visitor: func(_ *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
			out := make([]*common.Payload, len(ps))
			for i, p := range ps {
				out[i] = &common.Payload{Metadata: p.GetMetadata(), Data: append([]byte("S:"), p.GetData()...)}
			}
			return out, nil
		},
	})
}
