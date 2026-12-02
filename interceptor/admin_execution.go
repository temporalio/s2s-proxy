package interceptor

import (
	"context"
	"errors"

	commonpb "go.temporal.io/api/common/v1"
	historypb "go.temporal.io/api/history/v1"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	replicationpb "go.temporal.io/server/api/replication/v1"
)

// ExecutionKey identifies a single run on the local server.
type ExecutionKey struct {
	NamespaceID string
	WorkflowID  string
	RunID       string
}

// ExecutionClass is empty for an ordinary run, or names a verified system workflow family.
type ExecutionClass string

// ExecutionClassifier classifies an exact local run. If supplied, start is event 1
// from a trusted response from that server.
type ExecutionClassifier interface {
	Classify(ctx context.Context, key ExecutionKey, start *historypb.HistoryEvent) (ExecutionClass, error)
}

type executionVisitKey struct{}

type executionVisit struct {
	key        ExecutionKey
	history    *replicationpb.HistoryTaskAttributes
	classified bool
	class      ExecutionClass
}

func withExecution(ctx context.Context, namespaceID, workflowID, runID string) context.Context {
	return context.WithValue(ctx, executionVisitKey{}, &executionVisit{
		key: ExecutionKey{NamespaceID: namespaceID, WorkflowID: workflowID, RunID: runID},
	})
}

func withExecutionScope(ctx context.Context, opts AdminVisitOptions, namespaceID, workflowID, runID string) context.Context {
	if opts.ExecutionClassifier == nil {
		return ctx
	}
	return withExecution(ctx, namespaceID, workflowID, runID)
}

func withHistoryExecution(ctx context.Context, opts AdminVisitOptions, task *replicationpb.HistoryTaskAttributes) context.Context {
	if opts.ExecutionClassifier == nil {
		return ctx
	}
	visit := &executionVisit{
		key:     ExecutionKey{NamespaceID: task.GetNamespaceId(), WorkflowID: task.GetWorkflowId(), RunID: task.GetRunId()},
		history: task,
	}
	return context.WithValue(ctx, executionVisitKey{}, visit)
}

func withStateExecution(ctx context.Context, opts AdminVisitOptions, namespaceID, workflowID, runID string) context.Context {
	if opts.ExecutionClassifier == nil {
		return ctx
	}
	if parent, ok := ctx.Value(executionVisitKey{}).(*executionVisit); ok {
		// A mutation may omit identity already supplied by its parent.
		if (namespaceID == "" || namespaceID == parent.key.NamespaceID) &&
			(workflowID == "" || workflowID == parent.key.WorkflowID) &&
			(runID == "" || runID == parent.key.RunID) {
			return ctx
		}
		// Invalidate conflicting identity instead of inheriting the exemption.
		return withExecution(ctx, "", "", "")
	}
	return withExecution(ctx, namespaceID, workflowID, runID)
}

func withNewRunScope(ctx context.Context, opts AdminVisitOptions, runID string) context.Context {
	if opts.ExecutionClassifier == nil {
		return ctx
	}
	return withNewRun(ctx, runID)
}

func withNewRun(ctx context.Context, runID string) context.Context {
	if parent, ok := ctx.Value(executionVisitKey{}).(*executionVisit); ok {
		return withExecution(ctx, parent.key.NamespaceID, parent.key.WorkflowID, runID)
	}
	return withExecution(ctx, "", "", "")
}

func visitHistoryNewRun(ctx context.Context, opts AdminVisitOptions, blob *commonpb.DataBlob) error {
	if opts.ExecutionClassifier == nil || len(blob.GetData()) == 0 {
		return visitEventBlob(ctx, opts, blob)
	}

	visit, ok := ctx.Value(executionVisitKey{}).(*executionVisit)
	if !ok || visit.history == nil {
		return markVisitError(errors.New("new run history has no predecessor"))
	}
	task := visit.history
	runID := task.GetNewRunId()
	if runID == "" {
		// Older history tasks name the successor only in the predecessor's
		// terminal continue-as-new event, as in the server's replication path.
		lastBatch := task.GetEvents()
		if batches := task.GetEventsBatches(); len(batches) != 0 {
			lastBatch = batches[len(batches)-1]
		}
		events, _, err := decodeEventBlob(lastBatch)
		if err != nil {
			return markVisitError(err)
		}
		if len(events) != 0 {
			runID = events[len(events)-1].GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
		}
	}
	return visitEventBlob(withNewRun(ctx, runID), opts, blob)
}

func preserveExecution(ctx context.Context, opts AdminVisitOptions, start *historypb.HistoryEvent) (bool, error) {
	if opts.ExecutionClassifier == nil {
		return false, nil
	}
	visit, ok := ctx.Value(executionVisitKey{}).(*executionVisit)
	if !ok {
		return false, nil
	}
	key := visit.key
	if key.NamespaceID == "" || key.WorkflowID == "" || key.RunID == "" {
		return false, markVisitError(errors.New("replication payload has no exact execution identity"))
	}
	if namespaceID, ok := namespaceIDFrom(ctx); ok && namespaceID != "" && namespaceID != key.NamespaceID {
		return false, markVisitError(errors.New("replication payload namespace differs from execution namespace"))
	}
	if !visit.classified {
		class, err := opts.ExecutionClassifier.Classify(ctx, key, start)
		if err != nil {
			return false, markVisitError(err)
		}
		visit.class = class
		visit.classified = true
	}
	return visit.class != "", nil
}

func withRepairExecution(ctx context.Context, request any) context.Context {
	switch r := request.(type) {
	case *adminservice.GetWorkflowExecutionRawHistoryRequest:
		return withExecution(ctx, r.GetNamespaceId(), r.GetExecution().GetWorkflowId(), r.GetExecution().GetRunId())
	case *adminservice.GetWorkflowExecutionRawHistoryV2Request:
		return withExecution(ctx, r.GetNamespaceId(), r.GetExecution().GetWorkflowId(), r.GetExecution().GetRunId())
	case *adminservice.SyncWorkflowStateRequest:
		return withExecution(ctx, r.GetNamespaceId(), r.GetExecution().GetWorkflowId(), r.GetExecution().GetRunId())
	default:
		return ctx
	}
}
