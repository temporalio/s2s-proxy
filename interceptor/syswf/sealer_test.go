package syswf

import (
	"bytes"
	"testing"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"google.golang.org/protobuf/proto"
)

const sealedEncoding = "binary/encrypted"

func sealedPayload(p *common.Payload) bool {
	return string(p.GetMetadata()[metadataEncoding]) == sealedEncoding
}

// stubSealer stands in for the encryptor. It seals every payload to a fixed value, so a canary in one
// cannot survive, and encodes every failure the way the encryptor does, moving its message away.
// calls counts how many payloads it was asked to seal or open.
func stubSealer(open bool, calls *int) Sealer {
	s := Sealer{
		Open: open,
		Payloads: func(ps []*common.Payload) ([]*common.Payload, error) {
			if calls != nil {
				*calls += len(ps)
			}
			if open {
				return ps, nil
			}

			out := make([]*common.Payload, len(ps))
			for i := range ps {
				out[i] = &common.Payload{Metadata: map[string][]byte{metadataEncoding: []byte(sealedEncoding)}, Data: []byte("sealed")}
			}
			return out, nil
		},
		Failures: func(f *failure.Failure) error {
			if open {
				return nil
			}
			for c := f; c != nil; c = c.GetCause() {
				c.Message, c.StackTrace = "Encoded failure", ""
				c.EncodedAttributes = &common.Payload{Data: []byte("moved")}
			}
			return nil
		},
	}
	if !open {
		s.Sealed = sealedPayload
	}

	return s
}

// contains reports whether the wire form of m holds text. It does not use any walker, so it sees what the
// walkers cannot: it is the oracle the leak tests judge by.
func contains(t *testing.T, m proto.Message, text string) bool {
	t.Helper()

	data, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return bytes.Contains(data, []byte(text))
}
