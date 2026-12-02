package syswf

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	"go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/common/primitives"
	"go.temporal.io/server/common/searchattribute/sadefs"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// mark is a Visit that stamps every payload it reaches, standing in for sealing.
func mark(ps *common.Payloads) error {
	for _, p := range ps.GetPayloads() {
		p.Data = append([]byte("S:"), p.GetData()...)
	}

	return nil
}

func schedulerPayload(t *testing.T, encoding, name string, m proto.Message) *common.Payload {
	var data []byte
	var err error
	if encoding == encodingJSON {
		data, err = protojson.Marshal(m)
	} else {
		data, err = proto.Marshal(m)
	}
	require.NoError(t, err)

	return &common.Payload{Metadata: map[string][]byte{metadataEncoding: []byte(encoding), metadataMessageType: []byte(name)}, Data: data}
}

func TestSchedulerSealsOnlyUserData(t *testing.T) {
	args := &schedspb.StartScheduleArgs{
		Schedule: &schedulepb.Schedule{Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{
			StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
				WorkflowId: "target",
				Input:      &common.Payloads{Payloads: []*common.Payload{payload.EncodeString("secret")}},
			},
		}}},
		State: &schedspb.InternalState{ScheduleId: "sched", LastCompletionResult: &common.Payloads{Payloads: []*common.Payload{payload.EncodeString("result")}}},
	}

	for _, encoding := range []string{encodingJSON, encodingBinary} {
		t.Run(encoding, func(t *testing.T) {
			p := schedulerPayload(t, encoding, "temporal.server.api.schedule.v1.StartScheduleArgs", args)
			require.NoError(t, scheduler{}.Payload(Payload{Payload: p, Visit: mark}))

			got := &schedspb.StartScheduleArgs{}
			if encoding == encodingJSON {
				require.NoError(t, protojson.Unmarshal(p.GetData(), got))
			} else {
				require.NoError(t, proto.Unmarshal(p.GetData(), got))
			}

			input := got.GetSchedule().GetAction().GetStartWorkflow().GetInput().GetPayloads()[0]
			require.True(t, strings.HasPrefix(string(input.GetData()), "S:"), "action input is sealed")
			require.Equal(t, "target", got.GetSchedule().GetAction().GetStartWorkflow().GetWorkflowId(), "the rest stays readable")
			require.Equal(t, "sched", got.GetState().GetScheduleId())
			require.True(t, strings.HasPrefix(string(got.GetState().GetLastCompletionResult().GetPayloads()[0].GetData()), "S:"), "last result is sealed")
		})
	}
}

func TestSchedulerFailsClosed(t *testing.T) {
	t.Run("unknown message", func(t *testing.T) {
		p := schedulerPayload(t, encodingJSON, "temporal.server.api.schedule.v1.Surprise", &schedspb.StartWorkflowResponse{})
		require.Error(t, scheduler{}.Payload(Payload{Payload: p, Visit: mark}))
	})
	t.Run("undecodable message", func(t *testing.T) {
		p := &common.Payload{
			Metadata: map[string][]byte{metadataEncoding: []byte(encodingJSON), metadataMessageType: []byte("temporal.server.api.schedule.v1.StartScheduleArgs")},
			Data:     []byte("{not json"),
		}
		require.Error(t, scheduler{}.Payload(Payload{Payload: p, Visit: mark}))
	})
	t.Run("visit error", func(t *testing.T) {
		p := schedulerPayload(t, encodingJSON, "temporal.server.api.schedule.v1.FullUpdateRequest", &schedspb.FullUpdateRequest{Schedule: &schedulepb.Schedule{Action: &schedulepb.ScheduleAction{Action: &schedulepb.ScheduleAction_StartWorkflow{
			StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{Input: &common.Payloads{Payloads: []*common.Payload{payload.EncodeString("x")}}},
		}}}})
		require.Error(t, scheduler{}.Payload(Payload{Payload: p, Visit: func(*common.Payloads) error { return errors.New("boom") }}))
	})
}

func TestSchedulerLeavesPlainPayloads(t *testing.T) {
	p := payload.EncodeString("nominal")
	require.NoError(t, scheduler{}.Payload(Payload{Payload: p, Visit: mark}))
	require.Equal(t, payload.EncodeString("nominal").GetData(), p.GetData())
}

func TestRunsRemembersStart(t *testing.T) {
	runs := NewRuns()
	info := ExecutionInfo{NamespaceID: "ns", WorkflowID: "temporal-sys-scheduler:s", RunID: "run"}

	event := &history.HistoryEvent{
		EventId:   1,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
			WorkflowType: &common.WorkflowType{Name: "temporal-sys-scheduler-workflow"},
			TaskQueue:    &taskqueue.TaskQueue{},
			SearchAttributes: &common.SearchAttributes{IndexedFields: map[string]*common.Payload{
				sadefs.TemporalNamespaceDivision: payload.EncodeString("TemporalScheduler"),
			}},
		}},
	}
	event.GetWorkflowExecutionStartedEventAttributes().TaskQueue.Name = primitives.PerNSWorkerTaskQueue

	require.Nil(t, runs.Fill(info).Start)
	runs.Record(info, event)
	require.Equal(t, &Start{WorkflowType: "temporal-sys-scheduler-workflow", TaskQueue: primitives.PerNSWorkerTaskQueue, Division: "TemporalScheduler"}, runs.Fill(info).Start)

	other := info
	other.RunID = "other"
	require.Nil(t, runs.Fill(other).Start, "another run of the workflow is not the one remembered")

	runs.Record(ExecutionInfo{NamespaceID: "ns", WorkflowID: "wf"}, event)
	require.Nil(t, runs.Fill(ExecutionInfo{NamespaceID: "ns", WorkflowID: "wf"}).Start, "a run with no ID is not remembered")
}
