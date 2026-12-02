package syswf

import (
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/server/common/cache"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/common/searchattribute/sadefs"
)

const runsSize = 16_384

// Runs remembers how recently seen runs started, so that later messages of a
// run, which no longer carry its first event, can still be told apart. It is
// bounded, and a run it has forgotten is known by its workflow ID alone.
type Runs struct {
	cache cache.Cache
}

type runKey struct{ namespaceID, workflowID, runID string }

// NewRuns returns an empty Runs.
func NewRuns() *Runs {
	return &Runs{cache: cache.New(runsSize, nil)}
}

// Record remembers the start of the run named by info from the first event of
// its history. Anything else is ignored, as is a run with no complete identity.
func (r *Runs) Record(info ExecutionInfo, event *history.HistoryEvent) {
	attrs := event.GetWorkflowExecutionStartedEventAttributes()
	if r == nil || attrs == nil || event.GetEventType() != enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED || !info.complete() {
		return
	}

	start := &Start{WorkflowType: attrs.GetWorkflowType().GetName(), TaskQueue: attrs.GetTaskQueue().GetName()}
	if value := attrs.GetSearchAttributes().GetIndexedFields()[sadefs.TemporalNamespaceDivision]; value != nil {
		_ = payload.Decode(value, &start.Division)
	}

	r.cache.Put(info.key(), start)
}

// Fill returns info with the start of its run, when it is remembered.
func (r *Runs) Fill(info ExecutionInfo) ExecutionInfo {
	if r == nil || !info.complete() {
		return info
	}

	if start, ok := r.cache.Get(info.key()).(*Start); ok {
		info.Start = start
	}

	return info
}

func (i ExecutionInfo) complete() bool {
	return i.NamespaceID != "" && i.WorkflowID != "" && i.RunID != ""
}

func (i ExecutionInfo) key() runKey {
	return runKey{i.NamespaceID, i.WorkflowID, i.RunID}
}
