package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/proto"
)

func TestFor(t *testing.T) {
	for name, tc := range map[string]struct {
		info ExecutionInfo
		want string // the policy's name, "" for an ordinary run
		err  bool
	}{
		"ordinary":                         {ExecutionInfo{NamespaceID: "ns", WorkflowID: "wf"}, "", false},
		"no identity":                      {ExecutionInfo{}, "", false},
		"system workflow namespace":        {ExecutionInfo{NamespaceID: primitives.SystemNamespaceID, WorkflowID: "temporal-sys-tq-scanner"}, "system workflow namespace", false},
		"system workflow namespace, no ID": {ExecutionInfo{NamespaceID: primitives.SystemNamespaceID, WorkflowID: "wf"}, "", true},
		"scheduler":                        {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s"}, "scheduler", false},
		"worker deployment":                {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-worker-deployment:d"}, "worker deployment", false},
		"worker deployment version":        {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-worker-deployment-version:d:b"}, "worker deployment", false},
		"unknown system workflow":          {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-unknown:x"}, "", true},
		"scheduler prefix, near miss":      {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-schedule:x"}, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := For(tc.info)
			require.Equal(t, tc.err, err != nil)
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.Equal(t, tc.want, got.Name)
		})
	}
}

// Sealing or opening a payload whole changes the payload itself, though the
// encryptor's visitor hands back a new one rather than changing it.
func TestVisitWholeChangesThePayload(t *testing.T) {
	replace := func(m proto.Message) error {
		ps := m.(*common.Payloads)
		ps.Payloads[0] = &common.Payload{Data: []byte("opened")}
		return nil
	}

	sealed := &common.Payload{Data: []byte("sealed")}
	require.NoError(t, leaveAsIs(Payload{Open: true, Payload: sealed, Visit: replace}))
	require.Equal(t, "opened", string(sealed.GetData()))
}
