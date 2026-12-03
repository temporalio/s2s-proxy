package interceptor

import (
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Reasons a system run's payload is not readable, for metrics.
const (
	// unlistedType is a proto payload whose message type is not in
	// readableSystemTypes, an unknown one included.
	unlistedType = "unlisted_type"
	// unlistedPosition is a payload of any other encoding found where the
	// server's worker does not read one.
	unlistedPosition = "unlisted_position"
	// undecodable is a payload of a listed type that the proxy cannot see
	// into: it does not decode, or holds fields the proxy's protos do not
	// know, as one an older server wrote with fields since removed can.
	undecodable = "undecodable"
)

// readableSystemTypes names the proto messages that stay readable when they
// are a whole payload of a system workflow run (scheduler, batch, worker
// deployment). The server's own worker decodes payloads of these types, so
// the proxy must not seal them; payloads nested inside them are still sealed.
// Every payload of a system run that is not one of these types is sealed.
//
// Sources: the scheduler and worker deployment entries come from the tables
// in PR 354 (interceptor/syswf) checked against server v1.32.0
// (service/worker/scheduler, service/worker/workerdeployment). The batch entry
// is read by service/worker/batcher/workflow.go (BatchWorkflowProtobuf takes
// a BatchOperationInput as its workflow input).
//
// The Payload and Payloads wrappers are deliberately absent.
var readableSystemTypes = map[protoreflect.FullName]bool{
	// Scheduler.
	"temporal.server.api.schedule.v1.StartScheduleArgs":        true,
	"temporal.server.api.schedule.v1.FullUpdateRequest":        true,
	"temporal.server.api.schedule.v1.StartWorkflowRequest":     true,
	"temporal.server.api.schedule.v1.WatchWorkflowResponse":    true,
	"temporal.server.api.schedule.v1.StartWorkflowResponse":    true,
	"temporal.server.api.schedule.v1.WatchWorkflowRequest":     true,
	"temporal.server.api.schedule.v1.CancelWorkflowRequest":    true,
	"temporal.server.api.schedule.v1.TerminateWorkflowRequest": true,
	"temporal.server.api.schedule.v1.NextTimeCache":            true,
	"temporal.api.schedule.v1.SchedulePatch":                   true,

	// Batch.
	"temporal.server.api.batch.v1.BatchOperationInput": true,

	// Worker deployment, server package.
	"temporal.server.api.deployment.v1.AddVersionUpdateArgs":                              true,
	"temporal.server.api.deployment.v1.CheckTaskQueuesHavePollersActivityArgs":            true,
	"temporal.server.api.deployment.v1.CheckWorkerDeploymentUserDataPropagationRequest":   true,
	"temporal.server.api.deployment.v1.CreateRequestIDQueryResponse":                      true,
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentArgs":                        true,
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentResponse":                    true,
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentVersionArgs":                 true,
	"temporal.server.api.deployment.v1.CreateWorkerDeploymentVersionResponse":             true,
	"temporal.server.api.deployment.v1.DeleteDeploymentArgs":                              true,
	"temporal.server.api.deployment.v1.DeleteVersionActivityArgs":                         true,
	"temporal.server.api.deployment.v1.DeleteVersionArgs":                                 true,
	"temporal.server.api.deployment.v1.DeleteWorkerControllerInstanceInput":               true,
	"temporal.server.api.deployment.v1.DemoteVersionSignalArgs":                           true,
	"temporal.server.api.deployment.v1.DeploymentVersionData":                             true,
	"temporal.server.api.deployment.v1.DescribeVersionFromWorkerDeploymentActivityArgs":   true,
	"temporal.server.api.deployment.v1.DescribeVersionFromWorkerDeploymentActivityResult": true,
	"temporal.server.api.deployment.v1.ForceCANDeploymentSignalArgs":                      true,
	"temporal.server.api.deployment.v1.ForceCANVersionSignalArgs":                         true,
	"temporal.server.api.deployment.v1.IsVersionMissingTaskQueuesArgs":                    true,
	"temporal.server.api.deployment.v1.IsVersionMissingTaskQueuesResult":                  true,
	"temporal.server.api.deployment.v1.PropagatingRevisions":                              true,
	"temporal.server.api.deployment.v1.PropagationCompletionInfo":                         true,
	"temporal.server.api.deployment.v1.QueryDescribeVersionResponse":                      true,
	"temporal.server.api.deployment.v1.QueryDescribeWorkerDeploymentResponse":             true,
	"temporal.server.api.deployment.v1.RegisterWorkerInVersionArgs":                       true,
	"temporal.server.api.deployment.v1.RegisterWorkerInWorkerDeploymentArgs":              true,
	"temporal.server.api.deployment.v1.SetCurrentVersionArgs":                             true,
	"temporal.server.api.deployment.v1.SetCurrentVersionResponse":                         true,
	"temporal.server.api.deployment.v1.SetManagerIdentityArgs":                            true,
	"temporal.server.api.deployment.v1.SetManagerIdentityResponse":                        true,
	"temporal.server.api.deployment.v1.SetRampingVersionArgs":                             true,
	"temporal.server.api.deployment.v1.SetRampingVersionResponse":                         true,
	"temporal.server.api.deployment.v1.StartWorkerDeploymentRequest":                      true,
	"temporal.server.api.deployment.v1.StartWorkerDeploymentVersionRequest":               true,
	"temporal.server.api.deployment.v1.SyncDeploymentVersionUserDataRequest":              true,
	"temporal.server.api.deployment.v1.SyncDeploymentVersionUserDataResponse":             true,
	"temporal.server.api.deployment.v1.SyncDrainageInfoSignalArgs":                        true,
	"temporal.server.api.deployment.v1.SyncDrainageStatusSignalArgs":                      true,
	"temporal.server.api.deployment.v1.SyncUnversionedRampActivityArgs":                   true,
	"temporal.server.api.deployment.v1.SyncUnversionedRampActivityResponse":               true,
	"temporal.server.api.deployment.v1.SyncVersionStateActivityArgs":                      true,
	"temporal.server.api.deployment.v1.SyncVersionStateActivityResult":                    true,
	"temporal.server.api.deployment.v1.SyncVersionStateResponse":                          true,
	"temporal.server.api.deployment.v1.SyncVersionStateUpdateArgs":                        true,
	"temporal.server.api.deployment.v1.TaskQueueVersionData":                              true,
	"temporal.server.api.deployment.v1.UpdateComputeConfigArgs":                           true,
	"temporal.server.api.deployment.v1.UpdateComputeConfigResponse":                       true,
	"temporal.server.api.deployment.v1.UpdateVersionMetadataArgs":                         true,
	"temporal.server.api.deployment.v1.UpdateVersionMetadataResponse":                     true,
	"temporal.server.api.deployment.v1.UpdateWorkerControllerInstanceInput":               true,
	"temporal.server.api.deployment.v1.ValidateWorkerControllerInstanceSpecInput":         true,
	"temporal.server.api.deployment.v1.VersionLocalState":                                 true,
	"temporal.server.api.deployment.v1.WorkerDeploymentLocalState":                        true,
	"temporal.server.api.deployment.v1.WorkerDeploymentSummary":                           true,
	"temporal.server.api.deployment.v1.WorkerDeploymentVersion":                           true,
	"temporal.server.api.deployment.v1.WorkerDeploymentVersionData":                       true,
	"temporal.server.api.deployment.v1.WorkerDeploymentVersionSummary":                    true,
	"temporal.server.api.deployment.v1.WorkerDeploymentVersionWorkflowArgs":               true,
	"temporal.server.api.deployment.v1.WorkerDeploymentWorkflowArgs":                      true,
	"temporal.server.api.deployment.v1.WorkerDeploymentWorkflowMemo":                      true,

	// Worker deployment, public API packages the server types carry.
	"temporal.api.deployment.v1.ComputeStatus":                 true,
	"temporal.api.deployment.v1.Deployment":                    true,
	"temporal.api.deployment.v1.DeploymentInfo":                true,
	"temporal.api.deployment.v1.DeploymentListInfo":            true,
	"temporal.api.deployment.v1.InheritedAutoUpgradeInfo":      true,
	"temporal.api.deployment.v1.RoutingConfig":                 true,
	"temporal.api.deployment.v1.UpdateDeploymentMetadata":      true,
	"temporal.api.deployment.v1.VersionDrainageInfo":           true,
	"temporal.api.deployment.v1.VersionMetadata":               true,
	"temporal.api.deployment.v1.WorkerDeploymentInfo":          true,
	"temporal.api.deployment.v1.WorkerDeploymentOptions":       true,
	"temporal.api.deployment.v1.WorkerDeploymentVersion":       true,
	"temporal.api.deployment.v1.WorkerDeploymentVersionInfo":   true,
	"temporal.api.compute.v1.ComputeConfig":                    true,
	"temporal.api.compute.v1.ComputeConfigScalingGroup":        true,
	"temporal.api.compute.v1.ComputeConfigScalingGroupSummary": true,
	"temporal.api.compute.v1.ComputeConfigScalingGroupUpdate":  true,
	"temporal.api.compute.v1.ComputeConfigSummary":             true,
	"temporal.api.compute.v1.ComputeProvider":                  true,
	"temporal.api.compute.v1.ComputeScaler":                    true,
}

// excludedSystemTypes names the messages in the server's batch, deployment and
// schedule packages that are deliberately not readable, with the reason. It
// exists so a new message in those packages must be classified: a test fails
// until it is listed in one map or the other.
var excludedSystemTypes = map[protoreflect.FullName]string{
	"temporal.server.api.schedule.v1.BufferedStart":    "not seen passed as a payload in server v1.32.0 service/worker/scheduler; only held inside InternalState",
	"temporal.server.api.schedule.v1.CompletedResult":  "not seen passed as a payload in server v1.32.0 service/worker/scheduler; only held inside the schedule's state",
	"temporal.server.api.schedule.v1.InternalState":    "not seen passed as a payload in server v1.32.0 service/worker/scheduler; the worker keeps it in memory",
	"temporal.server.api.schedule.v1.DescribeResponse": "query result decoded by the frontend (workflow_handler.go DescribeSchedule), not carried in history; not seen passed as a payload in server v1.32.0 service/worker/scheduler",
}

// systemReadable reports whether p, a payload of a system run found on vctx,
// stays readable when sealing, and if not, the reason it is sealed whole:
// unlistedType or unlistedPosition. In order:
//
//  1. a memo value under a key the server owns on the run is readable;
//  2. a Payload or Payloads wrapper is readable, and what it wraps is judged
//     by readableAt;
//  3. any other proto payload is readable only if its type is in
//     readableSystemTypes;
//  4. a payload of any other encoding is readable only at a listed position,
//     see listedPosition.
//
// Customer memo values and failure attributes are sealed before this is
// asked.
func systemReadable(vctx *proxy.VisitPayloadsContext, p *common.Payload) (bool, string) {
	if key, ok := memoKeyOf(vctx, p); ok {
		run, _ := runFrom(vctx)
		if serverMemoKey(run.WorkflowID, key) {
			return true, ""
		}
	}

	return readableAtPosition(listedPosition(vctx), p)
}

// readableAt returns the rule of systemReadable bound to the position on vctx,
// for the payloads a wrapper found there holds: each is judged as if it sat
// where the wrapper does. A wrapped payload is never a memo value.
func readableAt(vctx *proxy.VisitPayloadsContext) func(*common.Payload) bool {
	listed := listedPosition(vctx)

	return func(p *common.Payload) bool {
		readable, _ := readableAtPosition(listed, p)
		return readable
	}
}

// unlistedReason is the reason p is sealed whole when it is not readable: a
// proto payload, wrapper or not, is an unlisted type, any other is at an
// unlisted position.
func unlistedReason(p *common.Payload) string {
	switch string(p.GetMetadata()[converter.MetadataEncoding]) {
	case converter.MetadataEncodingProto, converter.MetadataEncodingProtoJSON:
		return unlistedType
	default:
		return unlistedPosition
	}
}

// readableAtPosition is rules 2 through 4 of systemReadable for p, at a listed
// position or not.
func readableAtPosition(listed bool, p *common.Payload) (bool, string) {
	switch string(p.GetMetadata()[converter.MetadataEncoding]) {
	case converter.MetadataEncodingProto, converter.MetadataEncodingProtoJSON:
		name := protoreflect.FullName(p.GetMetadata()[converter.MetadataMessageType])
		if name == payloadName || name == payloadsName || readableSystemTypes[name] {
			return true, ""
		}

		return false, unlistedType
	default:
		if listed {
			return true, ""
		}

		return false, unlistedPosition
	}
}

// serverSignals names the signals the server sends its own system runs with
// an input that is not proto, which the run's worker decodes:
//
//   - sync-validation-status: sent to a worker deployment version run, which
//     receives it into a ValidationStatus struct sent as json/plain (server
//     v1.32.0 service/worker/workerdeployment/version_workflow.go:231-242).
//
// Any other signal's input on a system run is sealed unless it is a listed
// proto type.
var serverSignals = map[string]bool{
	"sync-validation-status": true,
}

// listedPosition reports whether the payloads on vctx sit where the server's
// worker decodes payloads that are not proto:
//
//   - a marker's details, which the SDK writes for side effects, versions and
//     local activities and replays from;
//   - an activity's result, such as the batcher's heartbeat details struct
//     returned as json/plain (server v1.32.0 service/worker/batcher
//     workflow.go);
//   - heartbeat details, tagged on the context by the generated visitor;
//   - the input of a signal the server sends one of its own system runs,
//     named in serverSignals.
//
// The position is told by vctx.Parent alone, and for a signal, its name. The
// payload visitor hands a message's own payload fields to the visitor with
// that message as Parent, and a marker's details, an activity completed
// event's result and a signal's input are their only ones: a marker's header
// and failure, and a signal's header, reach the visitor under their own
// messages. Matching p against the marker's details by pointer instead would
// read the other details entries while the visitor, running concurrently,
// writes them back.
func listedPosition(vctx *proxy.VisitPayloadsContext) bool {
	switch parent := vctx.Parent.(type) {
	case *history.MarkerRecordedEventAttributes, *history.ActivityTaskCompletedEventAttributes:
		return true
	case *history.WorkflowExecutionSignaledEventAttributes:
		return serverSignals[parent.GetSignalName()]
	default:
		return inHeartbeatDetails(vctx)
	}
}
