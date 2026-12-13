package interceptor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpaqueKind(t *testing.T) {
	// Paths the admin walker reports, one per shape.
	cases := map[string]string{
		"Messages/ReplicationTasks[0]/SyncHsmAttributes/StateMachineNode/Children[nexus]/MachinesById[op-1]/Data":                                                                          "hsm",
		"Messages/ReplicationTasks[0]/SyncWorkflowStateTaskAttributes/WorkflowState/ExecutionInfo/StateMachineTimers[0]/Infos[0]/Data":                                                     "hsm",
		"Messages/ReplicationTasks[0]/SyncVersionedTransitionTaskAttributes/VersionedTransitionArtifact/SyncWorkflowStateMutationAttributes/StateMutation/UpdatedSubStateMachines[0]/Data": "hsm",
		"Messages/ReplicationTasks[0]/SyncWorkflowStateTaskAttributes/WorkflowState/ChasmNodes[k]/Data":                                                                                    "chasm",
		"Messages/ReplicationTasks[0]/SyncWorkflowStateTaskAttributes/WorkflowState/ChasmNodes[k]/Metadata/ComponentAttributes/SideEffectTasks[0]/Data":                                    "chasm",
		"Tasks[0]/ChasmTaskInfo/Data":        "chasm",
		"Messages/ReplicationTasks[2]/Data":  "task",
		"ReplicationTasks[0]/Data":           "task",
		"Tasks[0]/Blob":                      "task",
		"DlqTasks[0]/Payload/Blob":           "task",
		"Token":                              "other",
		"Messages/ReplicationTasks[0]/Datas": "other",
	}

	for path, want := range cases {
		require.Equal(t, want, OpaqueKind(path), path)
	}
}
