package interceptor

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/history/v1"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	persistence "go.temporal.io/server/api/persistence/v1"
	replication "go.temporal.io/server/api/replication/v1"
	"google.golang.org/protobuf/proto"
)

func TestAdminEncryptorPreservesMixedReplicationRuns(t *testing.T) {
	cfg := reverseConfig(&fakeVault{})
	cfg.EncodeFailures = true
	var keys []ExecutionKey
	cfg.PreserveExecution = func(_ context.Context, key ExecutionKey, _ *history.HistoryEvent) (bool, error) {
		keys = append(keys, key)
		if key.RunID == "system" {
			return true, nil
		}
		return false, nil
	}
	encryptor := requireAdminEncryptor(t, cfg)

	system, ordinary := activityTaskIn("ns", payloads("system input")), activityTaskIn("ns", payloads("ordinary input"))
	for run, task := range map[string]*replication.ReplicationTask{"system": system, "ordinary": ordinary} {
		attrs := task.GetSyncActivityTaskAttributes()
		attrs.WorkflowId, attrs.RunId = "workflow", run
		attrs.LastFailure = &failure.Failure{Message: "activity failure"}
	}
	want := proto.Clone(system)
	reply := streamMessages(system, ordinary)
	stream := openStream(t, encryptor, &fakeClientStream{ctx: t.Context(), recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{reply}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, stream.RecvMsg(got))
	system, ordinary = got.GetMessages().GetReplicationTasks()[0], got.GetMessages().GetReplicationTasks()[1]

	require.Equal(t, []ExecutionKey{{"ns", "workflow", "system"}, {"ns", "workflow", "ordinary"}}, keys)
	require.True(t, proto.Equal(want, system))
	require.Equal(t, 1, sealedCount(ordinary.GetSyncActivityTaskAttributes().GetDetails()))
	require.Equal(t, "Encoded failure", ordinary.GetSyncActivityTaskAttributes().GetLastFailure().GetMessage())
}

func TestAdminEncryptorScopesSuccessorSeparately(t *testing.T) {
	for _, tc := range []struct {
		name          string
		batched       bool
		explicitRunID string
	}{
		{name: "legacy events"},
		{name: "legacy event batches", batched: true},
		{name: "explicit run ID", explicitRunID: "successor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := reverseConfig(&fakeVault{})
			var keys []ExecutionKey
			cfg.PreserveExecution = func(_ context.Context, key ExecutionKey, start *history.HistoryEvent) (bool, error) {
				keys = append(keys, key)
				if key.RunID == "successor" {
					require.EqualValues(t, 1, start.GetEventId())
					return true, nil
				}
				return false, nil
			}
			encryptor := requireAdminEncryptor(t, cfg)

			continuedRunID := "successor"
			if tc.explicitRunID != "" {
				continuedRunID = ""
			}
			previous, err := serializer.SerializeEvents([]*history.HistoryEvent{{
				EventId:   15,
				EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW,
				Attributes: &history.HistoryEvent_WorkflowExecutionContinuedAsNewEventAttributes{
					WorkflowExecutionContinuedAsNewEventAttributes: &history.WorkflowExecutionContinuedAsNewEventAttributes{
						NewExecutionRunId: continuedRunID,
						Input:             payloads("predecessor"),
					},
				},
			}})
			require.NoError(t, err)
			next := eventBlob(t, payloads("successor"))
			want := proto.Clone(next)
			attrs := &replication.HistoryTaskAttributes{
				NamespaceId: "ns", WorkflowId: "workflow", RunId: "previous",
				NewRunEvents: next, NewRunId: tc.explicitRunID,
			}
			if tc.batched {
				attrs.EventsBatches = []*common.DataBlob{eventBlob(t, payloads("first batch")), previous}
			} else {
				attrs.Events = previous
			}
			reply := dlqReply(&replication.ReplicationTask{
				Attributes: &replication.ReplicationTask_HistoryTaskAttributes{HistoryTaskAttributes: attrs},
			})
			require.NoError(t, adminCall(t, encryptor.Unary, new(adminservice.GetDLQReplicationMessagesRequest), reply, func() error { return nil }))
			require.Equal(t, []ExecutionKey{{"ns", "workflow", "previous"}, {"ns", "workflow", "successor"}}, keys)
			require.True(t, proto.Equal(want, next))
			events, err := serializer.DeserializeEvents(previous)
			require.NoError(t, err)
			require.Equal(t, 1, sealedCount(events[0].GetWorkflowExecutionContinuedAsNewEventAttributes().GetInput()))
		})
	}
}

func TestAdminEncryptorUsesRepairIdentityAndRejectsUnresolvedState(t *testing.T) {
	cfg := reverseConfig(&fakeVault{})
	exact := ExecutionKey{"ns", "workflow", "run"}
	cfg.PreserveExecution = func(_ context.Context, key ExecutionKey, _ *history.HistoryEvent) (bool, error) {
		if key != exact {
			return false, errors.New("execution not found")
		}
		return true, nil
	}
	encryptor := requireAdminEncryptor(t, cfg)
	execution := &common.WorkflowExecution{WorkflowId: exact.WorkflowID, RunId: exact.RunID}

	blob := eventBlob(t, payloads("history"))
	want := proto.Clone(blob)
	rawRequest := &adminservice.GetWorkflowExecutionRawHistoryV2Request{NamespaceId: exact.NamespaceID, Execution: execution}
	rawReply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*common.DataBlob{blob}}
	require.NoError(t, adminCall(t, encryptor.Unary, rawRequest, rawReply, func() error { return nil }))
	require.True(t, proto.Equal(want, blob))

	state := &persistence.WorkflowMutableStateMutation{
		ExecutionInfo: &persistence.WorkflowExecutionInfo{
			NamespaceId: "ns",
			WorkflowId:  "workflow",
			Memo:        map[string]*common.Payload{"ScheduleInfo": payloads("memo").Payloads[0]},
		},
		ExecutionState: &persistence.WorkflowExecutionState{RunId: "run"},
	}
	stateReply := &adminservice.SyncWorkflowStateResponse{
		VersionedTransitionArtifact: &replication.VersionedTransitionArtifact{
			StateAttributes: &replication.VersionedTransitionArtifact_SyncWorkflowStateMutationAttributes{
				SyncWorkflowStateMutationAttributes: &replication.SyncWorkflowStateMutationAttributes{StateMutation: state},
			},
		},
	}
	stateRequest := &adminservice.SyncWorkflowStateRequest{NamespaceId: exact.NamespaceID, Execution: execution}
	wantState := proto.Clone(state)
	require.NoError(t, adminCall(t, encryptor.Unary, stateRequest, stateReply, func() error { return nil }))
	require.True(t, proto.Equal(wantState, state))

	// The source chooses the current run when no run ID was requested. The
	// selected identity applies to the artifact's history as well as its state.
	stateRequest.Execution = &common.WorkflowExecution{WorkflowId: exact.WorkflowID}
	batch := eventBlob(t, payloads("state artifact history"))
	wantBatch := proto.Clone(batch)
	stateReply.VersionedTransitionArtifact.EventBatches = []*common.DataBlob{batch}
	require.NoError(t, adminCall(t, encryptor.Unary, stateRequest, stateReply, func() error { return nil }))
	require.True(t, proto.Equal(wantBatch, batch))
	require.True(t, proto.Equal(wantState, state))
	stateRequest.Execution = execution

	state.ExecutionState.RunId = "different"
	err := adminCall(t, encryptor.Unary, stateRequest, stateReply, func() error { return nil })
	requireGenericVisitError(t, err, "no exact execution identity")

	state.ExecutionState.RunId = exact.RunID
	state.UpdatedChasmNodes = map[string]*persistence.ChasmNode{
		"component": {Data: &common.DataBlob{Data: []byte("opaque")}},
	}
	err = adminCall(t, encryptor.Unary, stateRequest, stateReply, func() error { return nil })
	requireGenericVisitError(t, err, "cannot seal opaque chasm data")

	execution.RunId = "missing"
	err = adminCall(t, encryptor.Unary, rawRequest, rawReply, func() error { return nil })
	requireGenericVisitError(t, err, "execution not found")
}
