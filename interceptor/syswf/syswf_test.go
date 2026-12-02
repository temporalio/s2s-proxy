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
	run := func(workflowID string, start *Start) ExecutionInfo {
		return ExecutionInfo{NamespaceID: "ns", WorkflowID: workflowID, RunID: "run", Start: start}
	}

	for name, tc := range map[string]struct {
		info ExecutionInfo
		want string // the policy's name, "" for an ordinary run
		err  bool
	}{
		"ordinary":                      {run("wf", nil), "", false},
		"ordinary, known start":         {run("wf", &Start{WorkflowType: "mine", TaskQueue: "tq"}), "", false},
		"no identity":                   {ExecutionInfo{}, "", false},
		"system namespace":              {ExecutionInfo{NamespaceID: primitives.SystemNamespaceID, WorkflowID: "wf"}, "system namespace", false},
		"scheduler by id":               {run("temporal-sys-scheduler:s", nil), "scheduler", false},
		"scheduler by start":            {run("temporal-sys-scheduler:s", start("temporal-sys-scheduler-workflow", "TemporalScheduler")), "scheduler", false},
		"scheduler sentinel":            {run("temporal-sys-scheduler:s", start("temporal-sys-dummy-workflow", "TemporalSchedulerSentinel")), "scheduler", false},
		"scheduler id, other start":     {run("temporal-sys-scheduler:s", start("user-workflow", "")), "", true},
		"scheduler id, wrong queue":     {run("temporal-sys-scheduler:s", &Start{WorkflowType: "temporal-sys-scheduler-workflow", TaskQueue: "tq", Division: "TemporalScheduler"}), "", true},
		"worker deployment":             {run("temporal-sys-worker-deployment:d", nil), "worker deployment", false},
		"worker deployment version":     {run("temporal-sys-worker-deployment-version:d:b", nil), "worker deployment", false},
		"batch by start":                {run("my-job", start("temporal-sys-batch-workflow-protobuf", "TemporalBatcher")), "batch", false},
		"admin batch by start":          {run("my-job", start("temporal-sys-batch-workflow", "TemporalAdminBatcher")), "batch", false},
		"batch without start":           {run("my-job", nil), "", false},
		"unknown system id":             {run("temporal-sys-unknown:x", nil), "", true},
		"unknown system type, user id":  {run("mine", start("temporal-sys-unknown-workflow", "X")), "", true},
		"known system type, wrong div.": {run("mine", start("temporal-sys-batch-workflow", "Other")), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := For(tc.info)
			require.Equal(t, tc.err, err != nil)
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.Equal(t, tc.want, got.Name())
		})
	}
}
