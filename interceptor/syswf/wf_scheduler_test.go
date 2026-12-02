package syswf

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	sdkpb "go.temporal.io/api/sdk/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/payload"
	"google.golang.org/protobuf/proto"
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
			StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
				WorkflowId: "target",
				Input:      input,
				Memo:       &common.Memo{Fields: map[string]*common.Payload{"m": payload.EncodeString("memo")}},
				Header:     &common.Header{Fields: map[string]*common.Payload{"h": payload.EncodeString("header")}},
				UserMetadata: &sdkpb.UserMetadata{
					Summary: payload.EncodeString("summary"),
					Details: payload.EncodeString("details"),
				},
			},
		}},
	}
}

func userFailure() *failurepb.Failure {
	return &failurepb.Failure{
		Message: "failed",
		FailureInfo: &failurepb.Failure_ApplicationFailureInfo{ApplicationFailureInfo: &failurepb.ApplicationFailureInfo{
			Details: userPayloads("failure details"),
		}},
	}
}

// The scheduler worker reads everything but the data it starts workflows with,
// so that is all that may be sealed.
func TestSchedulerSealsOnlyUserData(t *testing.T) {
	const prefix = "temporal.server.api.schedule.v1."

	requireOnlyUserDataChanges(t, scheduler, prefix+"StartScheduleArgs", &schedspb.StartScheduleArgs{
		Schedule: scheduleStartingWorkflow(userPayloads("secret")),
		State: &schedspb.InternalState{
			ScheduleId:           "sched",
			LastCompletionResult: userPayloads("result"),
			ContinuedFailure:     userFailure(),
		},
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
	requireOnlyUserDataChanges(t, scheduler, prefix+"WatchWorkflowResponse", &schedspb.WatchWorkflowResponse{
		ResultFailure: &schedspb.WatchWorkflowResponse_Failure{Failure: userFailure()},
	})
}

// Everything the user put in the action is sealed, not just its input, and a
// failure's payloads are sealed while its message, which the worker reads when
// a schedule pauses on failure, is not.
func TestSchedulerSealsTheWholeActionAndFailurePayloads(t *testing.T) {
	sealed := protoPayload(t, "binary/protobuf", "temporal.server.api.schedule.v1.StartScheduleArgs", &schedspb.StartScheduleArgs{
		Schedule: scheduleStartingWorkflow(userPayloads("secret")),
		State:    &schedspb.InternalState{ContinuedFailure: userFailure()},
	})
	require.NoError(t, scheduler.Payload(Payload{Payload: sealed, Visit: mark}))

	args := &schedspb.StartScheduleArgs{}
	require.NoError(t, proto.Unmarshal(sealed.GetData(), args))
	start := args.GetSchedule().GetAction().GetStartWorkflow()
	for name, p := range map[string]*common.Payload{
		"input":           start.GetInput().GetPayloads()[0],
		"memo":            start.GetMemo().GetFields()["m"],
		"header":          start.GetHeader().GetFields()["h"],
		"summary":         start.GetUserMetadata().GetSummary(),
		"details":         start.GetUserMetadata().GetDetails(),
		"failure details": args.GetState().GetContinuedFailure().GetApplicationFailureInfo().GetDetails().GetPayloads()[0],
	} {
		require.True(t, bytes.HasPrefix(p.GetData(), []byte("S:")), "%s is sealed", name)
	}
	require.Equal(t, "failed", args.GetState().GetContinuedFailure().GetMessage(), "a failure's message stays readable")
}

// The SDK stores a side effect's result, such as the scheduler's tweakables, as a
// bare Payloads, which the worker decodes on every replay. It is left as it is.
func TestSchedulerLeavesSideEffectsAlone(t *testing.T) {
	for _, encoding := range encodings {
		tweakables := protoPayload(t, encoding, "temporal.api.common.v1.Payloads", userPayloads(`{"DefaultCatchupWindow":1}`))
		want := proto.Clone(tweakables)
		v := &visits{}

		require.NoError(t, scheduler.Payload(Payload{Payload: tweakables, Visit: v.visit}))
		require.Zero(t, v.n)
		require.True(t, proto.Equal(want, tweakables), encoding)
	}
}

// The user's memo entries are sealed whole, whatever they hold, and ScheduleInfo,
// which the server reads, is not.
func TestSchedulerSealsTheUserMemo(t *testing.T) {
	user := payload.EncodeString("user memo")
	require.NoError(t, scheduler.Payload(Payload{Payload: user, Memo: true, MemoKey: "owner", Visit: mark}))
	require.Equal(t, "S:", string(user.GetData()[:2]))

	info := &common.Payload{Metadata: map[string][]byte{metadataEncoding: []byte("binary/plain")}, Data: []byte("list info")}
	require.NoError(t, scheduler.Payload(Payload{Payload: info, Memo: true, MemoKey: scheduleInfoMemoKey, Visit: mark}))
	require.Equal(t, "list info", string(info.GetData()))

	v := &visits{}
	require.NoError(t, scheduler.Payload(Payload{Open: true, Payload: payload.EncodeString("x"), Memo: true, MemoKey: "owner", Visit: v.visit}))
	require.Equal(t, 1, v.n, "a user memo entry opens")
}

func TestSchedulerPropagatesASealingError(t *testing.T) {
	p := protoPayload(t, "json/protobuf", "temporal.server.api.schedule.v1.FullUpdateRequest",
		&schedspb.FullUpdateRequest{Schedule: scheduleStartingWorkflow(userPayloads("x"))})

	require.Error(t, scheduler.Payload(Payload{Payload: p, Visit: func(proto.Message) error { return errors.New("boom") }}))
}
