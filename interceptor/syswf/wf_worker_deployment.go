package syswf

import (
	"strings"

	_ "go.temporal.io/server/api/deployment/v1" // registers the message types
	"go.temporal.io/server/common/worker_versioning"
)

// workerDeployment is the deployment workflow and the version workflow, whose
// ID prefix extends the deployment's. Their payloads are the messages listed
// below and are left as they are, user-provided version metadata included,
// until their user data is listed here as the scheduler's is. A message not
// listed is an error. See [messages.payload]. Each message is linked to its
// definition in README.md.
type workerDeployment struct{}

func (workerDeployment) Name() string { return "worker deployment" }

func (workerDeployment) Match(info ExecutionInfo) bool {
	return strings.HasPrefix(info.WorkflowID, worker_versioning.WorkerDeploymentWorkflowIDPrefix)
}

func (workerDeployment) Payload(p Payload) error {
	return deploymentMessages.payload(p)
}

// deploymentPackage is the proto package of the messages below.
const deploymentPackage = "temporal.server.api.deployment.v1"

// deploymentMessageNames is every top-level message of deploymentPackage. A
// test fails when the server's package gains or loses one, so that a server
// upgrade is decided here and not found out when replication stalls.
var deploymentMessageNames = []string{
	"temporal.server.api.deployment.v1.AddVersionUpdateArgs",
	"temporal.server.api.deployment.v1.CheckTaskQueuesHavePollersActivityArgs",
	"temporal.server.api.deployment.v1.CheckWorkerDeploymentUserDataPropagationRequest",
	"temporal.server.api.deployment.v1.CreateRequestIDQueryResponse",
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentArgs",
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentResponse",
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentVersionArgs",
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentVersionResponse",
	"temporal.server.api.deployment.v1.DeleteDeploymentArgs",
	"temporal.server.api.deployment.v1.DeleteVersionActivityArgs",
	"temporal.server.api.deployment.v1.DeleteVersionArgs",
	"temporal.server.api.deployment.v1.DeleteWorkerControllerInstanceInput",
	"temporal.server.api.deployment.v1.DemoteVersionSignalArgs",
	"temporal.server.api.deployment.v1.DeploymentVersionData",
	"temporal.server.api.deployment.v1.DescribeVersionFromWorkerDeploymentActivityArgs",
	"temporal.server.api.deployment.v1.DescribeVersionFromWorkerDeploymentActivityResult",
	"temporal.server.api.deployment.v1.ForceCANDeploymentSignalArgs",
	"temporal.server.api.deployment.v1.ForceCANVersionSignalArgs",
	"temporal.server.api.deployment.v1.IsVersionMissingTaskQueuesArgs",
	"temporal.server.api.deployment.v1.IsVersionMissingTaskQueuesResult",
	"temporal.server.api.deployment.v1.PropagatingRevisions",
	"temporal.server.api.deployment.v1.PropagationCompletionInfo",
	"temporal.server.api.deployment.v1.QueryDescribeVersionResponse",
	"temporal.server.api.deployment.v1.QueryDescribeWorkerDeploymentResponse",
	"temporal.server.api.deployment.v1.RegisterWorkerInVersionArgs",
	"temporal.server.api.deployment.v1.RegisterWorkerInWorkerDeploymentArgs",
	"temporal.server.api.deployment.v1.SetCurrentVersionArgs",
	"temporal.server.api.deployment.v1.SetCurrentVersionResponse",
	"temporal.server.api.deployment.v1.SetManagerIdentityArgs",
	"temporal.server.api.deployment.v1.SetManagerIdentityResponse",
	"temporal.server.api.deployment.v1.SetRampingVersionArgs",
	"temporal.server.api.deployment.v1.SetRampingVersionResponse",
	"temporal.server.api.deployment.v1.StartWorkerDeploymentRequest",
	"temporal.server.api.deployment.v1.StartWorkerDeploymentVersionRequest",
	"temporal.server.api.deployment.v1.SyncDeploymentVersionUserDataRequest",
	"temporal.server.api.deployment.v1.SyncDeploymentVersionUserDataResponse",
	"temporal.server.api.deployment.v1.SyncDrainageInfoSignalArgs",
	"temporal.server.api.deployment.v1.SyncDrainageStatusSignalArgs",
	"temporal.server.api.deployment.v1.SyncUnversionedRampActivityArgs",
	"temporal.server.api.deployment.v1.SyncUnversionedRampActivityResponse",
	"temporal.server.api.deployment.v1.SyncVersionStateActivityArgs",
	"temporal.server.api.deployment.v1.SyncVersionStateActivityResult",
	"temporal.server.api.deployment.v1.SyncVersionStateResponse",
	"temporal.server.api.deployment.v1.SyncVersionStateUpdateArgs",
	"temporal.server.api.deployment.v1.TaskQueueVersionData",
	"temporal.server.api.deployment.v1.UpdateComputeConfigArgs",
	"temporal.server.api.deployment.v1.UpdateComputeConfigResponse",
	"temporal.server.api.deployment.v1.UpdateVersionMetadataArgs",
	"temporal.server.api.deployment.v1.UpdateVersionMetadataResponse",
	"temporal.server.api.deployment.v1.UpdateWorkerControllerInstanceInput",
	"temporal.server.api.deployment.v1.ValidateWorkerControllerInstanceSpecInput",
	"temporal.server.api.deployment.v1.VersionLocalState",
	"temporal.server.api.deployment.v1.WorkerDeploymentLocalState",
	"temporal.server.api.deployment.v1.WorkerDeploymentSummary",
	"temporal.server.api.deployment.v1.WorkerDeploymentVersion",
	"temporal.server.api.deployment.v1.WorkerDeploymentVersionData",
	"temporal.server.api.deployment.v1.WorkerDeploymentVersionSummary",
	"temporal.server.api.deployment.v1.WorkerDeploymentVersionWorkflowArgs",
	"temporal.server.api.deployment.v1.WorkerDeploymentWorkflowArgs",
	"temporal.server.api.deployment.v1.WorkerDeploymentWorkflowMemo",
}

var deploymentMessages = registeredMessages(deploymentMessageNames...)
