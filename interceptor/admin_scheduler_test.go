package interceptor

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/history/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/proxy/pkg/codec"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	persistence "go.temporal.io/server/api/persistence/v1"
	replication "go.temporal.io/server/api/replication/v1"
	schedulespb "go.temporal.io/server/api/schedule/v1"
	"google.golang.org/protobuf/proto"
)

const testScheduleWorkflowID = schedulerWorkflowIDPrefix + "my-schedule"

// schedulerHistory is a V1 schedule's history, with customer data nested in
// its own payloads and the server's own data beside it.
type schedulerHistory struct {
	args    *schedulespb.StartScheduleArgs
	update  *schedulespb.FullUpdateRequest
	watched *schedulespb.WatchWorkflowResponse
	memo    map[string]*common.Payload
	// sideEffect is a MutableSideEffect marker's data, the scheduler's alone,
	// which the SDK stores as a Payloads proto wrapped in a payload: the very
	// message customer data comes in.
	sideEffect *common.Payloads
	// ownFailure is the failure of one of the scheduler's activities.
	ownFailure *failure.Failure
}

func newSchedulerHistory(t *testing.T, args *schedulespb.StartScheduleArgs) schedulerHistory {
	t.Helper()

	return schedulerHistory{
		args: args,
		update: &schedulespb.FullUpdateRequest{
			Schedule:      scheduleWithInput(payloads("secret update input")),
			ConflictToken: 2,
		},
		watched: &schedulespb.WatchWorkflowResponse{
			Status:        enums.WORKFLOW_EXECUTION_STATUS_FAILED,
			ResultFailure: &schedulespb.WatchWorkflowResponse_Failure{Failure: appFailure("secret watched failure", "secret stack")},
		},
		memo: map[string]*common.Payload{
			schedulerMemoInfoKey: {Metadata: map[string][]byte{codec.MetadataEncoding: []byte("binary/plain")}, Data: []byte("list info")},
			"customer":           payloads("secret memo").Payloads[0],
		},
		sideEffect: &common.Payloads{Payloads: []*common.Payload{protoPayload(t, payloads("tweakables"))}},
		ownFailure: appFailure("scheduler activity failed", "scheduler stack"),
	}
}

func plaintextArgs() *schedulespb.StartScheduleArgs {
	return &schedulespb.StartScheduleArgs{
		Schedule: scheduleWithInput(payloads("secret action input")),
		State: &schedulespb.InternalState{
			ScheduleId:           "my-schedule",
			LastCompletionResult: payloads("secret last result"),
		},
	}
}

func scheduleWithInput(input *common.Payloads) *schedulepb.Schedule {
	return &schedulepb.Schedule{
		Action: &schedulepb.ScheduleAction{
			Action: &schedulepb.ScheduleAction_StartWorkflow{
				StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{WorkflowId: "wf", Input: input},
			},
		},
	}
}

func (h schedulerHistory) events(t *testing.T) []*history.HistoryEvent {
	t.Helper()

	return []*history.HistoryEvent{
		{
			EventId:   1,
			EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
			Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
				WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
					Input: protoPayloads(t, h.args),
					Memo:  &common.Memo{Fields: cloneMemo(h.memo)},
				},
			},
		},
		{
			EventId:   2,
			EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
			Attributes: &history.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
				WorkflowExecutionSignaledEventAttributes: &history.WorkflowExecutionSignaledEventAttributes{
					SignalName: "update",
					Input:      protoPayloads(t, h.update),
				},
			},
		},
		{
			EventId:   3,
			EventType: enums.EVENT_TYPE_MARKER_RECORDED,
			Attributes: &history.HistoryEvent_MarkerRecordedEventAttributes{
				MarkerRecordedEventAttributes: &history.MarkerRecordedEventAttributes{
					MarkerName: "MutableSideEffect",
					Details:    map[string]*common.Payloads{"data": proto.Clone(h.sideEffect).(*common.Payloads)},
				},
			},
		},
		{
			EventId:   4,
			EventType: enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
			Attributes: &history.HistoryEvent_ActivityTaskCompletedEventAttributes{
				ActivityTaskCompletedEventAttributes: &history.ActivityTaskCompletedEventAttributes{
					Result: protoPayloads(t, h.watched),
				},
			},
		},
		{
			EventId:   5,
			EventType: enums.EVENT_TYPE_ACTIVITY_TASK_FAILED,
			Attributes: &history.HistoryEvent_ActivityTaskFailedEventAttributes{
				ActivityTaskFailedEventAttributes: &history.ActivityTaskFailedEventAttributes{
					Failure: proto.Clone(h.ownFailure).(*failure.Failure),
				},
			},
		},
	}
}

// historyTask is a replication task carrying events for workflowID.
func historyTask(t *testing.T, workflowID string, events []*history.HistoryEvent) *replication.ReplicationTask {
	t.Helper()

	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)

	return &replication.ReplicationTask{
		Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
			HistoryTaskAttributes: &replication.HistoryTaskAttributes{
				NamespaceId: "ns-id",
				WorkflowId:  workflowID,
				Events:      blob,
			},
		},
	}
}

func taskEvents(t *testing.T, r *adminservice.GetDLQReplicationMessagesResponse) []*history.HistoryEvent {
	t.Helper()

	events, err := serializer.DeserializeEvents(r.GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.NoError(t, err)
	require.Len(t, events, 5)

	return events
}

func protoPayloads(t *testing.T, m proto.Message) *common.Payloads {
	t.Helper()
	return &common.Payloads{Payloads: []*common.Payload{protoPayload(t, m)}}
}

// protoPayload encodes m the way the scheduler's payload converter does.
func protoPayload(t *testing.T, m proto.Message) *common.Payload {
	t.Helper()

	data, err := proto.Marshal(m)
	require.NoError(t, err)

	return &common.Payload{
		Metadata: map[string][]byte{
			codec.MetadataEncoding: []byte(encodingProto),
			metadataMessageType:    []byte(m.ProtoReflect().Descriptor().FullName()),
		},
		Data: data,
	}
}

// decodeAs requires p to be readable as a T, the way the scheduler reads it.
func decodeAs[T proto.Message](t *testing.T, p *common.Payload, into T) T {
	t.Helper()

	require.Equal(t, encodingProto, string(p.GetMetadata()[codec.MetadataEncoding]), "scheduler payloads stay readable")
	require.NoError(t, proto.Unmarshal(p.GetData(), into))

	return into
}

func cloneMemo(m map[string]*common.Payload) map[string]*common.Payload {
	out := make(map[string]*common.Payload, len(m))
	for k, v := range m {
		out[k] = proto.Clone(v).(*common.Payload)
	}

	return out
}

// sealReply seals reply the way the client facing the plaintext cluster does,
// with failures encoded.
func sealReply(t *testing.T, v Vault, reply any) error {
	t.Helper()

	cfg := reverseConfig(v)
	cfg.EncodeFailures = true

	return adminCall(t, requireAdminEncryptor(t, cfg).Unary, &adminservice.GetDLQReplicationMessagesRequest{}, reply, func() error { return nil })
}

// openReply opens reply the way the client facing the encrypted cluster does.
func openReply(t *testing.T, reply any) {
	t.Helper()

	e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
	require.NoError(t, adminCall(t, e.Unary, &adminservice.GetDLQReplicationMessagesRequest{}, reply, func() error { return nil }))
}

func TestAdminEncryptorSchedulerHistory(t *testing.T) {
	h := newSchedulerHistory(t, plaintextArgs())
	reply := dlqReply(historyTask(t, testScheduleWorkflowID, h.events(t)))

	require.NoError(t, sealReply(t, &fakeVault{}, reply))
	events := taskEvents(t, reply)

	t.Run("the scheduler's input stays readable with the customer's data inside it sealed", func(t *testing.T) {
		args := decodeAs(t, events[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0], &schedulespb.StartScheduleArgs{})
		require.Equal(t, "my-schedule", args.GetState().GetScheduleId())
		require.Equal(t, 1, sealedCount(args.GetSchedule().GetAction().GetStartWorkflow().GetInput()))
		require.Equal(t, 1, sealedCount(args.GetState().GetLastCompletionResult()))
	})

	t.Run("only the customer's memo is sealed", func(t *testing.T) {
		memo := events[0].GetWorkflowExecutionStartedEventAttributes().GetMemo().GetFields()
		require.Equal(t, "list info", string(memo[schedulerMemoInfoKey].GetData()))
		require.True(t, isSealed(memo["customer"]))
	})

	t.Run("signals stay readable with the customer's data inside them sealed", func(t *testing.T) {
		update := decodeAs(t, events[1].GetWorkflowExecutionSignaledEventAttributes().GetInput().GetPayloads()[0], &schedulespb.FullUpdateRequest{})
		require.Equal(t, int64(2), update.GetConflictToken())
		require.Equal(t, 1, sealedCount(update.GetSchedule().GetAction().GetStartWorkflow().GetInput()))
	})

	t.Run("the scheduler's own data is left alone", func(t *testing.T) {
		require.True(t, proto.Equal(h.sideEffect, events[2].GetMarkerRecordedEventAttributes().GetDetails()["data"]),
			"a side effect is left as it is, though it wraps the messages customer data comes in")
		require.True(t, proto.Equal(h.ownFailure, events[4].GetActivityTaskFailedEventAttributes().GetFailure()))
	})

	t.Run("a watched workflow's failure is sealed inside the activity result", func(t *testing.T) {
		watched := decodeAs(t, events[3].GetActivityTaskCompletedEventAttributes().GetResult().GetPayloads()[0], &schedulespb.WatchWorkflowResponse{})
		require.Equal(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, watched.GetStatus())
		requireFailureSealed(t, watched.GetFailure())
	})

	t.Run("the other side opens it all back", func(t *testing.T) {
		openReply(t, reply)
		requireSchedulerHistory(t, h, taskEvents(t, reply))
	})
}

// requireSchedulerHistory requires events to be h's history in plaintext.
func requireSchedulerHistory(t *testing.T, h schedulerHistory, events []*history.HistoryEvent) {
	t.Helper()

	started := events[0].GetWorkflowExecutionStartedEventAttributes()
	require.True(t, proto.Equal(h.args, decodeAs(t, started.GetInput().GetPayloads()[0], &schedulespb.StartScheduleArgs{})))
	require.True(t, proto.Equal(&common.Memo{Fields: h.memo}, started.GetMemo()))
	require.True(t, proto.Equal(h.update, decodeAs(t, events[1].GetWorkflowExecutionSignaledEventAttributes().GetInput().GetPayloads()[0], &schedulespb.FullUpdateRequest{})))
	require.True(t, proto.Equal(h.watched, decodeAs(t, events[3].GetActivityTaskCompletedEventAttributes().GetResult().GetPayloads()[0], &schedulespb.WatchWorkflowResponse{})))
	require.True(t, proto.Equal(h.ownFailure, events[4].GetActivityTaskFailedEventAttributes().GetFailure()))
}

func TestAdminEncryptorSchedulerDataAlreadySealed(t *testing.T) {
	// A schedule created through the proxy: its action input arrived sealed.
	args := plaintextArgs()
	args.Schedule = scheduleWithInput(sealed(t, "secret action input"))
	h := newSchedulerHistory(t, args)
	h.memo["customer"] = sealed(t, "secret memo").Payloads[0]

	v := &fakeVault{}
	reply := dlqReply(historyTask(t, testScheduleWorkflowID, h.events(t)))
	require.NoError(t, sealReply(t, v, reply))

	got := decodeAs(t, taskEvents(t, reply)[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0], &schedulespb.StartScheduleArgs{})
	require.True(t, proto.Equal(args.GetSchedule(), got.GetSchedule()), "sealed data is not sealed again")

	// The last completion result, the update's input, and the watched failure's
	// attributes; nothing that was already sealed.
	sealedCalls, _ := v.calls()
	require.Equal(t, 3, sealedCalls)
}

func TestAdminEncryptorSchedulerSealedWhole(t *testing.T) {
	// What the proxy did before it knew about schedules: the scheduler's input
	// sealed whole. Opening restores it, customer data and all.
	h := newSchedulerHistory(t, plaintextArgs())
	events := h.events(t)
	started := events[0].GetWorkflowExecutionStartedEventAttributes()
	started.Input = sealedPayloads(t, started.GetInput())

	reply := dlqReply(historyTask(t, testScheduleWorkflowID, events))
	openReply(t, reply)

	requireSchedulerHistory(t, h, taskEvents(t, reply))
}

func TestAdminEncryptorSealsOtherWorkflowsWhole(t *testing.T) {
	h := newSchedulerHistory(t, plaintextArgs())
	reply := dlqReply(historyTask(t, "customer-workflow", h.events(t)))

	require.NoError(t, sealReply(t, &fakeVault{}, reply))

	events := taskEvents(t, reply)
	require.Equal(t, 1, sealedCount(events[0].GetWorkflowExecutionStartedEventAttributes().GetInput()))
	require.True(t, isSealed(events[0].GetWorkflowExecutionStartedEventAttributes().GetMemo().GetFields()[schedulerMemoInfoKey]))
	requireFailureSealed(t, events[4].GetActivityTaskFailedEventAttributes().GetFailure())
}

func TestAdminEncryptorSchedulerMutableStateMemo(t *testing.T) {
	h := newSchedulerHistory(t, plaintextArgs())
	reply := &adminservice.DescribeMutableStateResponse{
		DatabaseMutableState: &persistence.WorkflowMutableState{
			ExecutionInfo: &persistence.WorkflowExecutionInfo{
				NamespaceId: "ns-id",
				WorkflowId:  testScheduleWorkflowID,
				Memo:        cloneMemo(h.memo),
			},
		},
	}

	require.NoError(t, sealReply(t, &fakeVault{}, reply))

	memo := reply.GetDatabaseMutableState().GetExecutionInfo().GetMemo()
	require.Equal(t, "list info", string(memo[schedulerMemoInfoKey].GetData()))
	require.True(t, isSealed(memo["customer"]))
}

func TestAdminEncryptorSchedulerRawHistory(t *testing.T) {
	// Raw history names no workflow of its own; the request does.
	h := newSchedulerHistory(t, plaintextArgs())
	blob, err := serializer.SerializeEvents(h.events(t))
	require.NoError(t, err)

	req := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: "ns-id",
		Execution:   &common.WorkflowExecution{WorkflowId: testScheduleWorkflowID},
	}
	reply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*common.DataBlob{blob}}

	e := requireAdminEncryptor(t, reverseConfig(&fakeVault{}))
	require.NoError(t, adminCall(t, e.Unary, req, reply, func() error { return nil }))

	events, err := serializer.DeserializeEvents(reply.GetHistoryBatches()[0])
	require.NoError(t, err)
	args := decodeAs(t, events[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0], &schedulespb.StartScheduleArgs{})
	require.Equal(t, 1, sealedCount(args.GetSchedule().GetAction().GetStartWorkflow().GetInput()))
}

func TestAdminEncryptorSchedulerUndecodablePayload(t *testing.T) {
	bad := &common.Payload{
		Metadata: map[string][]byte{
			codec.MetadataEncoding: []byte(encodingProto),
			metadataMessageType:    []byte("temporal.server.api.schedule.v1.StartScheduleArgs"),
		},
		Data: []byte("\xff\xff secret"),
	}
	events := []*history.HistoryEvent{{
		EventId:   1,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
				Input: &common.Payloads{Payloads: []*common.Payload{bad}},
			},
		},
	}}

	t.Run("sealing refuses what it cannot look inside", func(t *testing.T) {
		reply := dlqReply(historyTask(t, testScheduleWorkflowID, events))
		require.Error(t, sealReply(t, &fakeVault{}, reply))
	})

	t.Run("opening passes it through", func(t *testing.T) {
		reply := dlqReply(historyTask(t, testScheduleWorkflowID, events))
		openReply(t, reply)

		got, err := serializer.DeserializeEvents(reply.GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
		require.NoError(t, err)
		require.True(t, proto.Equal(bad, got[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0]))
	})
}

// sealedPayloads seals ps whole, under a throwaway vault.
func sealedPayloads(t *testing.T, ps *common.Payloads) *common.Payloads {
	t.Helper()

	chain := codec.NewChain(codec.WithCipher(&cipher{ctx: t.Context(), ns: testNamespace, v: &fakeVault{}}))
	out, err := chain.Encode(ps.GetPayloads())
	require.NoError(t, err)

	return &common.Payloads{Payloads: out}
}

func TestAdminEncryptorSchedulerMemoVisitedConcurrently(t *testing.T) {
	// Memo entries are visited concurrently, each written back into the memo's
	// map; telling them apart must not read that map meanwhile. Run with -race.
	h := newSchedulerHistory(t, plaintextArgs())
	for i := range 64 {
		h.memo[fmt.Sprintf("customer-%d", i)] = payloads("secret memo").Payloads[0]
	}

	reply := dlqReply(historyTask(t, testScheduleWorkflowID, h.events(t)))
	require.NoError(t, sealReply(t, &fakeVault{}, reply))

	memo := taskEvents(t, reply)[0].GetWorkflowExecutionStartedEventAttributes().GetMemo().GetFields()
	for key, p := range memo {
		if key == schedulerMemoInfoKey {
			require.Equal(t, "list info", string(p.GetData()))
		} else {
			require.True(t, isSealed(p), key)
		}
	}
}

func TestAdminEncryptorSchedulerLeavesItsOwnProtosAlone(t *testing.T) {
	// Proto payloads that are not schedulerCustomerDataTypes are the
	// scheduler's alone, even when they hold public messages.
	own := []*common.Payload{
		protoPayload(t, payloads("tweakables")),
		protoPayload(t, &schedulespb.StartWorkflowResponse{RunId: "run"}),
		{
			Metadata: map[string][]byte{
				codec.MetadataEncoding: []byte(encodingProto),
				metadataMessageType:    []byte("temporal.server.api.schedule.v1.NoSuchMessage"),
			},
			Data: []byte("unknown to this proxy"),
		},
	}
	events := []*history.HistoryEvent{{
		EventId:   1,
		EventType: enums.EVENT_TYPE_MARKER_RECORDED,
		Attributes: &history.HistoryEvent_MarkerRecordedEventAttributes{
			MarkerRecordedEventAttributes: &history.MarkerRecordedEventAttributes{
				MarkerName: "LocalActivity",
				Details:    map[string]*common.Payloads{"result": {Payloads: own}},
			},
		},
	}}

	reply := dlqReply(historyTask(t, testScheduleWorkflowID, events))
	require.NoError(t, sealReply(t, &fakeVault{}, reply))

	got, err := serializer.DeserializeEvents(reply.GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.NoError(t, err)
	require.True(t, proto.Equal(&common.Payloads{Payloads: own}, got[0].GetMarkerRecordedEventAttributes().GetDetails()["result"]))
}

func TestAdminEncryptorSchedulerLocalActivityResult(t *testing.T) {
	// WatchWorkflow also runs as a local activity, whose result is a marker's.
	watched := &schedulespb.WatchWorkflowResponse{
		Status:        enums.WORKFLOW_EXECUTION_STATUS_COMPLETED,
		ResultFailure: &schedulespb.WatchWorkflowResponse_Result{Result: payloads("secret watched result")},
	}
	events := []*history.HistoryEvent{{
		EventId:   1,
		EventType: enums.EVENT_TYPE_MARKER_RECORDED,
		Attributes: &history.HistoryEvent_MarkerRecordedEventAttributes{
			MarkerRecordedEventAttributes: &history.MarkerRecordedEventAttributes{
				MarkerName: "LocalActivity",
				Details:    map[string]*common.Payloads{"result": protoPayloads(t, watched)},
			},
		},
	}}

	reply := dlqReply(historyTask(t, testScheduleWorkflowID, events))
	require.NoError(t, sealReply(t, &fakeVault{}, reply))

	got, err := serializer.DeserializeEvents(reply.GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.NoError(t, err)
	result := decodeAs(t, got[0].GetMarkerRecordedEventAttributes().GetDetails()["result"].GetPayloads()[0], &schedulespb.WatchWorkflowResponse{})
	require.Equal(t, 1, sealedCount(result.GetResult()))
}
