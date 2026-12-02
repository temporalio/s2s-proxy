package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/primitives"
)

func TestFor(t *testing.T) {
	start := func(workflowType, division string) *Start {
		return &Start{WorkflowType: workflowType, TaskQueue: primitives.PerNSWorkerTaskQueue, Division: division}
	}

	for name, tc := range map[string]struct {
		info   ExecutionInfo
		policy Policy
		err    bool
	}{
		"ordinary":                  {ExecutionInfo{NamespaceID: "ns", WorkflowID: "wf"}, nil, false},
		"system namespace":          {ExecutionInfo{NamespaceID: primitives.SystemNamespaceID, WorkflowID: "wf"}, skip{}, false},
		"scheduler by id":           {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s"}, scheduler{}, false},
		"scheduler by start":        {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s", Start: start("temporal-sys-scheduler-workflow", "TemporalScheduler")}, scheduler{}, false},
		"scheduler sentinel":        {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s", Start: start("temporal-sys-dummy-workflow", "TemporalSchedulerSentinel")}, scheduler{}, false},
		"scheduler id, other start": {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s", Start: start("user-workflow", "")}, nil, true},
		"scheduler id, wrong queue": {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s", Start: &Start{WorkflowType: "temporal-sys-scheduler-workflow", TaskQueue: "tq", Division: "TemporalScheduler"}}, nil, true},
		"worker deployment":         {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-worker-deployment:d"}, workerDeployment{}, false},
		"deployment version":        {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-worker-deployment-version:d:b"}, workerDeployment{}, false},
		"unknown system prefix":     {ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-unknown:x"}, nil, true},
		"user id, system start":     {ExecutionInfo{NamespaceID: "ns", WorkflowID: "mine", Start: start("temporal-sys-scheduler-workflow", "TemporalScheduler")}, nil, false},
		"no identity":               {ExecutionInfo{}, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := For(tc.info)
			require.Equal(t, tc.err, err != nil)
			require.Equal(t, tc.policy, got)
		})
	}
}
