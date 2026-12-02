package syswf

import (
	"strings"

	"go.temporal.io/server/common/primitives"
)

// scheduler is the workflow behind a schedule, which the server replays
// itself. Its payloads are left as they are.
type scheduler struct{}

func (scheduler) Match(info ExecutionInfo) bool {
	return strings.HasPrefix(info.WorkflowID, primitives.ScheduleWorkflowIDPrefix)
}

func (scheduler) Action() Action { return Skip }
