package proxy

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/common/persistence/serialization"
	"go.temporal.io/server/common/primitives"
	"go.temporal.io/server/common/searchattribute/sadefs"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/temporalio/s2s-proxy/interceptor"
)

func executionStart(workflowType, taskQueue, division string) *historypb.HistoryEvent {
	return &historypb.HistoryEvent{
		EventId:   1,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
				WorkflowType: &commonpb.WorkflowType{Name: workflowType},
				TaskQueue:    &taskqueuepb.TaskQueue{Name: taskQueue},
				SearchAttributes: &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{
					sadefs.TemporalNamespaceDivision: payload.EncodeString(division),
				}},
			},
		},
	}
}

func TestClassifyExecutionStart(t *testing.T) {
	for _, tc := range []struct {
		workflowType string
		division     string
		class        interceptor.ExecutionClass
	}{
		{"temporal-sys-scheduler-workflow", "TemporalScheduler", "scheduler"},
		{"temporal-sys-dummy-workflow", "TemporalSchedulerSentinel", "scheduler_sentinel"},
		{"temporal-sys-batch-workflow", "TemporalBatcher", "batch"},
		{"temporal-sys-batch-workflow", "TemporalAdminBatcher", "batch"},
		{"temporal-sys-batch-workflow-protobuf", "TemporalBatcher", "batch"},
		{"temporal-sys-batch-workflow-protobuf", "TemporalAdminBatcher", "batch"},
		{"temporal-sys-worker-deployment-workflow", "TemporalWorkerDeployment", "worker_deployment"},
		{"temporal-sys-worker-deployment-version-workflow", "TemporalWorkerDeployment", "worker_deployment_version"},
		{"unknown", "TemporalScheduler", ""},
	} {
		t.Run(tc.workflowType+"/"+tc.division, func(t *testing.T) {
			class, err := classifyExecutionStart(executionStart(tc.workflowType, primitives.PerNSWorkerTaskQueue, tc.division))
			require.NoError(t, err)
			require.Equal(t, tc.class, class)

			for _, start := range []*historypb.HistoryEvent{
				executionStart(tc.workflowType, "application-queue", tc.division),
				executionStart(tc.workflowType, primitives.PerNSWorkerTaskQueue, "other"),
			} {
				class, err := classifyExecutionStart(start)
				require.NoError(t, err)
				require.Empty(t, class)
			}
		})
	}
	_, err := classifyExecutionStart(&historypb.HistoryEvent{EventId: 1})
	require.ErrorContains(t, err, "missing a valid start event")
}

type historyReaderFunc func(context.Context, *adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error)

func (f historyReaderFunc) GetWorkflowExecutionRawHistoryV2(ctx context.Context, req *adminservice.GetWorkflowExecutionRawHistoryV2Request, _ ...grpc.CallOption) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
	return f(ctx, req)
}

func TestExecutionClassifierCachesExactRunsAndRetriesReads(t *testing.T) {
	key := interceptor.ExecutionKey{NamespaceID: "ns", WorkflowID: "workflow", RunID: "run"}
	start := executionStart("temporal-sys-scheduler-workflow", primitives.PerNSWorkerTaskQueue, "TemporalScheduler")
	blob, err := serialization.NewSerializer().SerializeEvents([]*historypb.HistoryEvent{start})
	require.NoError(t, err)

	var requests []*adminservice.GetWorkflowExecutionRawHistoryV2Request
	var redirection []string
	reader := historyReaderFunc(func(ctx context.Context, req *adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
		requests = append(requests, req)
		md, _ := metadata.FromOutgoingContext(ctx)
		redirection = md.Get("xdc-redirection")
		if len(requests) == 1 {
			return nil, errors.New("temporarily unavailable")
		}
		return &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*commonpb.DataBlob{blob}}, nil
	})

	c := newExecutionClassifier(t.Context(), reader)
	_, err = c.Classify(t.Context(), key, nil)
	require.ErrorContains(t, err, "temporarily unavailable")
	for range 2 {
		class, err := c.Classify(t.Context(), key, nil)
		require.NoError(t, err)
		require.Equal(t, interceptor.ExecutionClass("scheduler"), class)
	}
	require.Len(t, requests, 2)
	require.Equal(t, []string{"false"}, redirection)
	require.Equal(t, &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId:     key.NamespaceID,
		Execution:       &commonpb.WorkflowExecution{WorkflowId: key.WorkflowID, RunId: key.RunID},
		StartEventId:    1,
		EndEventId:      2,
		MaximumPageSize: 1,
	}, requests[1])

	key.RunID = "successor"
	class, err := c.Classify(t.Context(), key, executionStart("application", "application-queue", ""))
	require.NoError(t, err)
	require.Empty(t, class)
	class, err = c.Classify(t.Context(), key, nil)
	require.NoError(t, err)
	require.Empty(t, class)
	require.Len(t, requests, 2, "trusted start and ordinary cached result require no RPC")
}

func TestExecutionClassifierKeepsSharedLookupAfterCallerCancels(t *testing.T) {
	start := executionStart("application", "application-queue", "")
	blob, err := serialization.NewSerializer().SerializeEvents([]*historypb.HistoryEvent{start})
	require.NoError(t, err)

	lookupStarted := make(chan struct{}, 1)
	releaseLookup := make(chan struct{})
	reader := historyReaderFunc(func(ctx context.Context, _ *adminservice.GetWorkflowExecutionRawHistoryV2Request) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
		lookupStarted <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-releaseLookup:
			return &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*commonpb.DataBlob{blob}}, nil
		}
	})

	c := newExecutionClassifier(t.Context(), reader)
	key := interceptor.ExecutionKey{NamespaceID: "ns", WorkflowID: "workflow", RunID: "run"}
	firstCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := c.Classify(firstCtx, key, nil)
		first <- err
	}()
	<-lookupStarted
	cancel()
	require.ErrorIs(t, <-first, context.Canceled)

	close(releaseLookup)
	class, err := c.Classify(t.Context(), key, nil)
	require.NoError(t, err)
	require.Empty(t, class)
	require.Empty(t, lookupStarted, "the next caller shares the same lookup or its cached result")
}
