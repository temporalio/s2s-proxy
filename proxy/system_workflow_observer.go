package proxy

import (
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"

	"github.com/temporalio/s2s-proxy/metrics"
)

// systemWorkflowObserver counts the payloads of system workflows that a policy handled
// in place of sealing them whole, and logs the workflow, throttled, since every
// task of a run reports the same one. A workflow with a system ID that is not
// the server's own shows up here, as a namespace that should not have one.
type systemWorkflowObserver struct {
	logger log.Logger
}

func newSystemWorkflowObserver(logger log.Logger) systemWorkflowObserver {
	return systemWorkflowObserver{logger: log.NewThrottledLogger(logger, func() float64 { return 1 })}
}

func (o systemWorkflowObserver) SystemWorkflowPayloads(policy, direction, namespaceID, workflowID string) {
	metrics.EncryptionSystemWorkflowPayloads.WithLabelValues(policy, direction, namespaceID).Inc()
	o.logger.Info("Handled payloads of a system workflow by its policy instead of sealing them whole",
		tag.NewStringTag("policy", policy), tag.NewStringTag("direction", direction),
		tag.NewStringTag("namespace_id", namespaceID), tag.WorkflowID(workflowID))
}
