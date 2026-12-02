package interceptor

import (
	"context"
	"errors"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	persistencepb "go.temporal.io/server/api/persistence/v1"
	replicationpb "go.temporal.io/server/api/replication/v1"
)

// ExecutionKey identifies a single run on the local server.
type ExecutionKey struct {
	NamespaceID string
	WorkflowID  string
	RunID       string
}

// ExecutionPreserver reports whether a verified local run should cross replication
// with its original payloads. A non-nil start is event 1 from the local server.
type ExecutionPreserver func(ctx context.Context, key ExecutionKey, start *historypb.HistoryEvent) (bool, error)

type executionTask interface {
	GetNamespaceId() string
	GetWorkflowId() string
	GetRunId() string
}

type executionVisitKey struct{}

type executionVisit struct {
	key        ExecutionKey
	classified bool
	preserve   bool
}

// accepts reports whether every identity field named by other agrees with key.
func (key ExecutionKey) accepts(other ExecutionKey) bool {
	return (other.NamespaceID == "" || other.NamespaceID == key.NamespaceID) &&
		(other.WorkflowID == "" || other.WorkflowID == key.WorkflowID) &&
		(other.RunID == "" || other.RunID == key.RunID)
}

func withExecution(ctx context.Context, key ExecutionKey) context.Context {
	return context.WithValue(ctx, executionVisitKey{}, &executionVisit{key: key})
}

func withTaskExecution(ctx context.Context, opts AdminVisitOptions, task executionTask) context.Context {
	namespaceID := task.GetNamespaceId()
	ctx = withNamespaceID(ctx, namespaceID)
	if opts.PreserveExecution == nil {
		return ctx
	}
	return withExecution(ctx, ExecutionKey{namespaceID, task.GetWorkflowId(), task.GetRunId()})
}

func withStateExecution(ctx context.Context, opts AdminVisitOptions, info *persistencepb.WorkflowExecutionInfo, state *persistencepb.WorkflowExecutionState) context.Context {
	namespaceID := info.GetNamespaceId()
	ctx = withNamespaceID(ctx, namespaceID)
	if opts.PreserveExecution == nil {
		return ctx
	}
	key := ExecutionKey{namespaceID, info.GetWorkflowId(), state.GetRunId()}
	if parent, ok := ctx.Value(executionVisitKey{}).(*executionVisit); ok {
		// A mutation may omit identity already supplied by its parent.
		if parent.key.accepts(key) {
			return ctx
		}
		// Invalidate conflicting identity instead of inheriting the exemption.
		key = ExecutionKey{}
	}
	return withExecution(ctx, key)
}

func withNewRun(ctx context.Context, opts AdminVisitOptions, runID string) context.Context {
	if opts.PreserveExecution == nil {
		return ctx
	}
	if parent, ok := ctx.Value(executionVisitKey{}).(*executionVisit); ok {
		key := parent.key
		key.RunID = runID
		return withExecution(ctx, key)
	}
	return withExecution(ctx, ExecutionKey{})
}

// visitHistoryTask visits the predecessor under the execution scope established
// by the generated visitor, then establishes a separate scope for the successor.
func visitHistoryTask(ctx context.Context, opts AdminVisitOptions, _ string, task *replicationpb.HistoryTaskAttributes) error {
	if err := visitEventBlob(ctx, opts, task.GetEvents()); err != nil {
		return err
	}
	for _, batch := range task.GetEventsBatches() {
		if err := visitEventBlob(ctx, opts, batch); err != nil {
			return err
		}
	}
	blob := task.GetNewRunEvents()
	if opts.PreserveExecution == nil || len(blob.GetData()) == 0 {
		return visitEventBlob(ctx, opts, blob)
	}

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
			last := events[len(events)-1]
			if last.GetEventType() == enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_CONTINUED_AS_NEW {
				runID = last.GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
			}
		}
	}
	return visitEventBlob(withNewRun(ctx, opts, runID), opts, blob)
}

func preserveExecution(ctx context.Context, opts AdminVisitOptions, start *historypb.HistoryEvent) (bool, error) {
	if opts.PreserveExecution == nil {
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
		preserve, err := opts.PreserveExecution(ctx, key, start)
		if err != nil {
			return false, markVisitError(err)
		}
		visit.preserve = preserve
		visit.classified = true
	}
	return visit.preserve, nil
}

// withRepairExecution scopes a raw-history or state-repair reply to its request.
func withRepairExecution(ctx context.Context, request any, artifact *replicationpb.VersionedTransitionArtifact) context.Context {
	var key ExecutionKey
	if request, ok := request.(interface {
		GetNamespaceId() string
		GetExecution() *commonpb.WorkflowExecution
	}); ok {
		execution := request.GetExecution()
		key = ExecutionKey{request.GetNamespaceId(), execution.GetWorkflowId(), execution.GetRunId()}
	}

	if artifact != nil {
		mutation := artifact.GetSyncWorkflowStateMutationAttributes().GetStateMutation()
		info, state := mutation.GetExecutionInfo(), mutation.GetExecutionState()
		if snapshot := artifact.GetSyncWorkflowStateSnapshotAttributes().GetState(); snapshot != nil {
			info, state = snapshot.GetExecutionInfo(), snapshot.GetExecutionState()
		}
		reported := ExecutionKey{info.GetNamespaceId(), info.GetWorkflowId(), state.GetRunId()}
		// SyncWorkflowState can resolve the current run. Use the returned ID to
		// scope the entire artifact, even if the current run has since changed.
		if key.RunID == "" {
			key.RunID = reported.RunID
		}
		if !key.accepts(reported) {
			key = ExecutionKey{}
		}
	}
	return withExecution(ctx, key)
}
