package syswf

import (
	"strings"

	_ "go.temporal.io/server/api/deployment/v1" // registers the message types
	"go.temporal.io/server/common/worker_versioning"
)

// workerDeployment is the deployment workflow and the version workflow, whose
// ID prefix extends the deployment's. Their payloads are messages of the server's
// deployment package and are left as they are, user-provided version metadata
// included, until their user data is listed here as the scheduler's is. A message
// from anywhere else is an error. See [messages.payload].
type workerDeployment struct{}

func (workerDeployment) Name() string { return "worker deployment" }

func (workerDeployment) Match(info ExecutionInfo) bool {
	return strings.HasPrefix(info.WorkflowID, worker_versioning.WorkerDeploymentWorkflowIDPrefix)
}

// deploymentMessages is every message type a worker deployment payload may hold.
var deploymentMessages = messagePackages("temporal.server.api.deployment.v1")

func (workerDeployment) Payload(p Payload) error {
	return deploymentMessages.payload("worker deployment", p)
}
