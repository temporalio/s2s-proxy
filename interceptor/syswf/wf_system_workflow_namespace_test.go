package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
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
			require.Equal(t, tc.want, systemWorkflowNamespace.matches(tc.info))
		})
	}
}
