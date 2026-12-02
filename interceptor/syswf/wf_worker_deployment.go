package syswf

import (
	_ "go.temporal.io/server/api/deployment/v1" // registers the message types
	"go.temporal.io/server/common/worker_versioning"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// workerDeployment is the deployment workflow and the version workflow, whose
// ID prefix extends the deployment's. Everything they hold is sealed, including
// the user-provided version metadata, bar the Readable positions, each of which a
// replay of the server's own histories showed its worker decoding. Their messages are the ones listed below, and a
// message not listed is an error. Each message is linked to its definition in
// README.md.
var workerDeployment = &Policy{
	Name:     "worker deployment",
	Prefix:   worker_versioning.WorkerDeploymentWorkflowIDPrefix,
	Messages: deploymentMessages(),
	Opaque:   conflictTokens(),
	Readable: []Readable{
		sdkMarkers,
		{
			Parent: "temporal.api.history.v1.ActivityTaskCompletedEventAttributes",
			Why:    "the results of the activities it runs, such as whether a task queue has pollers, which the workflow decodes",
		},
		{
			Parent: "temporal.api.history.v1.WorkflowExecutionSignaledEventAttributes",
			Why:    "the signals the server sends it, such as the validation status of a version, which the workflow decodes",
		},
	},
}

// conflictTokens lists every conflict_token the deployment messages carry. The server mints each as a
// concurrency token that a caller hands back to detect a concurrent change, so none holds user data.
func conflictTokens() map[protoreflect.FullName]string {
	const why = "a concurrency token the server mints and a caller hands back, never user data"

	tokens := map[protoreflect.FullName]string{}
	for _, message := range []string{
		"CreateRequestIDQueryResponse", "CreateWorkerDeploymentResponse", "SetCurrentVersionArgs",
		"SetCurrentVersionResponse", "SetManagerIdentityArgs", "SetManagerIdentityResponse",
		"SetRampingVersionArgs", "SetRampingVersionResponse", "WorkerDeploymentLocalState",
	} {
		tokens[deploymentPackage+"."+protoreflect.FullName(message)+".conflict_token"] = why
	}

	return tokens
}

// The proto packages of the messages below: the server's own, and the public API's that they carry.
const (
	deploymentPackage    = "temporal.server.api.deployment.v1"
	deploymentAPIPackage = "temporal.api.deployment.v1"
	computeAPIPackage    = "temporal.api.compute.v1"
)

// deploymentMessages is every message a deployment payload may hold. All are sealed in full, bar the
// bare Payloads the SDK wraps a side effect's value in, which the worker reads.
func deploymentMessages() messages {
	var names []string
	for _, listed := range [][]string{deploymentMessageNames, deploymentAPIMessageNames, computeAPIMessageNames} {
		names = append(names, listed...)
	}

	known := registeredMessages(names...)
	known[payloadsWrapperName] = payloadsWrapper

	return known
}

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

// deploymentAPIMessageNames is every top-level message of deploymentAPIPackage, the public API's, which the
// server's deployment messages carry. A test fails when that package gains or loses one.
var deploymentAPIMessageNames = []string{
	"temporal.api.deployment.v1.ComputeStatus",
	"temporal.api.deployment.v1.Deployment",
	"temporal.api.deployment.v1.DeploymentInfo",
	"temporal.api.deployment.v1.DeploymentListInfo",
	"temporal.api.deployment.v1.InheritedAutoUpgradeInfo",
	"temporal.api.deployment.v1.RoutingConfig",
	"temporal.api.deployment.v1.UpdateDeploymentMetadata",
	"temporal.api.deployment.v1.VersionDrainageInfo",
	"temporal.api.deployment.v1.VersionMetadata",
	"temporal.api.deployment.v1.WorkerDeploymentInfo",
	"temporal.api.deployment.v1.WorkerDeploymentOptions",
	"temporal.api.deployment.v1.WorkerDeploymentVersion",
	"temporal.api.deployment.v1.WorkerDeploymentVersionInfo",
}

// computeAPIMessageNames is every top-level message of computeAPIPackage, the public API's, which a deployment's
// compute configuration is made of. A test fails when that package gains or loses one.
var computeAPIMessageNames = []string{
	"temporal.api.compute.v1.ComputeConfig",
	"temporal.api.compute.v1.ComputeConfigScalingGroup",
	"temporal.api.compute.v1.ComputeConfigScalingGroupSummary",
	"temporal.api.compute.v1.ComputeConfigScalingGroupUpdate",
	"temporal.api.compute.v1.ComputeConfigSummary",
	"temporal.api.compute.v1.ComputeProvider",
	"temporal.api.compute.v1.ComputeScaler",
}
