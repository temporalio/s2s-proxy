package syswf

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/payload"
	"google.golang.org/protobuf/types/known/durationpb"
)

func userPayloads(values ...string) *common.Payloads {
	out := &common.Payloads{}
	for _, v := range values {
		out.Payloads = append(out.Payloads, payload.EncodeString(v))
	}

	return out
}

func scheduleStartingWorkflow(input *common.Payloads) *schedulepb.Schedule {
	return &schedulepb.Schedule{
		Spec: &schedulepb.ScheduleSpec{Jitter: durationpb.New(1)},
		Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{
			StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{WorkflowId: "target", Input: input},
		}},
	}
}

// The scheduler worker reads everything but the data it starts workflows with,
// so that is all that may be sealed.
func TestSchedulerSealsOnlyUserData(t *testing.T) {
	const prefix = "temporal.server.api.schedule.v1."

	requireOnlyUserDataChanges(t, scheduler, prefix+"StartScheduleArgs", &schedspb.StartScheduleArgs{
		Schedule: scheduleStartingWorkflow(userPayloads("secret")),
		State:    &schedspb.InternalState{ScheduleId: "sched", LastCompletionResult: userPayloads("result")},
	})
	requireOnlyUserDataChanges(t, scheduler, prefix+"FullUpdateRequest", &schedspb.FullUpdateRequest{
		Schedule:      scheduleStartingWorkflow(userPayloads("secret")),
		ConflictToken: 7,
	})
	requireOnlyUserDataChanges(t, scheduler, prefix+"StartWorkflowRequest", &schedspb.StartWorkflowRequest{
		Request: &workflowservice.StartWorkflowExecutionRequest{WorkflowId: "target", Input: userPayloads("secret")},
	})
	requireOnlyUserDataChanges(t, scheduler, prefix+"WatchWorkflowResponse", &schedspb.WatchWorkflowResponse{
		ResultFailure: &schedspb.WatchWorkflowResponse_Result{Result: userPayloads("result")},
	})
}

func TestSchedulerPropagatesASealingError(t *testing.T) {
	p := protoPayload(t, "json/protobuf", "temporal.server.api.schedule.v1.FullUpdateRequest",
		&schedspb.FullUpdateRequest{Schedule: scheduleStartingWorkflow(userPayloads("x"))})

	require.Error(t, scheduler.Payload(Payload{Payload: p, Visit: func(*common.Payloads) error { return errors.New("boom") }}))
}

// The SDK wraps the value of a MutableSideEffect marker in a bare Payloads. The scheduler's worker
// reads the tweakables in it on every replay, and cannot read them sealed. Found by the compatibility
// suite in saas-s2s-proxy, where the Cloud scheduler panicked decoding them.
func TestSchedulerLeavesAMarkersPayloadsWrapperReadable(t *testing.T) {
	p := protoPayload(t, "binary/protobuf", "temporal.api.common.v1.Payloads", userPayloads(`{"Version":9}`))
	want := string(p.GetData())

	require.NoError(t, scheduler.Payload(Payload{Payload: p, Visit: mark}))
	require.Equal(t, want, string(p.GetData()))
}
