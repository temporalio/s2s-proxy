package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/common/primitives"
)

func TestSystemWorkflowNamespaceMatch(t *testing.T) {
	for name, tc := range map[string]struct {
		info ExecutionInfo
		want bool
	}{
		"a server workflow":           {ExecutionInfo{NamespaceID: primitives.SystemNamespaceID, WorkflowID: "temporal-sys-tq-scanner"}, true},
		"no prefix":                   {ExecutionInfo{NamespaceID: primitives.SystemNamespaceID, WorkflowID: "wf"}, false},
		"prefix in another namespace": {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-tq-scanner"}, false},
		"neither":                     {ExecutionInfo{NamespaceID: "ns", WorkflowID: "wf"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, systemWorkflowNamespace{}.Match(tc.info))
		})
	}
}

func TestSystemWorkflowNamespacePayloads(t *testing.T) {
	visited := 0
	visit := func(*common.Payloads) error { visited++; return nil }

	t.Run("sealing leaves the payload alone", func(t *testing.T) {
		p := payload.EncodeString("value")
		require.NoError(t, systemWorkflowNamespace{}.Payload(Payload{Payload: p, Visit: visit}))
		require.Zero(t, visited)
		require.Equal(t, payload.EncodeString("value").GetData(), p.GetData())
	})

	t.Run("opening still opens, for a payload a peer sealed whole", func(t *testing.T) {
		require.NoError(t, systemWorkflowNamespace{}.Payload(Payload{Open: true, Payload: payload.EncodeString("value"), Visit: visit}))
		require.Equal(t, 1, visited)
	})
}
