# syswf

Workflows the Temporal server owns (schedules, worker deployments) are run by the server's **system worker**, which
has no encryption codec. A payload it decodes has to stay readable on the cluster it runs on, or replay breaks.
Everything else a system workflow holds is, or may be, the customer's, and is sealed.

The package fails closed in both directions. A payload or failure nobody listed as readable is sealed, so a field
forgotten here makes a replay fail loudly and customer data cannot be left in the clear by omission. Anything not
recognised is an error: the call or stream message fails and nothing is sent to the peer.

## The model

A `Policy` is declared in its own `wf_*.go` file:

```go
var scheduler = &Policy{
	Name:     "scheduler",
	Prefix:   primitives.ScheduleWorkflowIDPrefix,
	Messages: schedulerMessages,
	Opaque:   map[protoreflect.FullName]string{...},
	Readable: []Readable{sdkMarkers, {Parent: "temporal.api.common.v1.Memo", Key: "ScheduleInfo", Why: "..."}},
}
```

- `Prefix` is the start of the workflow IDs it claims. Matching is by ID only (see Known limits).
- `Messages` is every proto message its payloads may hold. Each is decoded and **every payload and failure in it is
  sealed**, found by walking its descriptor. An unlisted message is an error. `readable` on an entry means the
  worker decodes the whole message, so none of it is sealed.
- `Readable` is every other position whose payloads stay readable, with what reads it. It names the parent message
  and, for a map such as a memo, the key.
- `Opaque` lists the `bytes` fields that hold no customer data, each with why. The walk cannot look inside one.

## How a payload reaches a policy

1. The generated admin visitor puts the namespace ID and workflow ID of the message being visited on the context. A
   reply that names no execution, such as raw history, takes the workflow ID of its request.
2. `systemWorkflowPayloads` (`interceptor/admin_system_workflows.go`) wraps the payload visitor and calls `For` with
   that identity. `For` returns a policy, `nil` for an ordinary workflow (sealed whole, as before), or an error.
3. The policy seals through a `Sealer`, the encryptor's own work, so keys, namespace binding and metrics stay the
   encryptor's. It walks messages itself, because the proxy library's walker reaches nothing inside a
   server-internal message such as a schedule's.
4. It then checks that every payload it did not list as readable is sealed, and fails the message if one is not.
5. Opening runs the same path in reverse and must be its exact inverse.

## Controls

| Control | What it guarantees |
|---|---|
| Seal by default | A field nobody listed is sealed, new fields included |
| Check after sealing (`Sealer.requireSealed`) | A payload left readable fails the message |
| Unclaimed `temporal-sys-` ID, or unprefixed workflow in the system namespace | An error, so a new server workflow is never sent unreviewed |
| Message tables, decode errors | An unlisted, newer or garbled message is an error and never passes |
| `bytes` not in `Opaque`, and `Any` | An error, at build time and at run time, since they could hold a payload the walk cannot see |
| Explicit message lists | No package wildcards. A server upgrade that adds a message fails a test |
| Errors are `VisitError`s | The peer gets a generic status. The cause is logged locally |

## Tests that guard it

- **Replay the server's own histories, sealed** (`interceptor/system_workflow_replay_test.go`). The histories the
  server keeps for its schedulers and deployments get canaries planted where a customer's data sits, go through the
  encryptor as a system workflow's by raw history and by replication task, and are replayed with the server's own
  workflow code and no codec. It requires that the history replays, no canary is readable, opening gives the history
  back, and the same history sealed as an ordinary workflow's does not replay, so the replay could notice a payload
  left sealed. This finds a payload the worker decodes that nobody listed.
- **Canaries by descriptor** (`canary_test.go`). Every payload and failure a table message can reach is filled,
  sealed, and searched for in the wire form, with no walker involved.
- **No unclassified `bytes`**, **a shared suite** for every policy, **lists match the proto registry**, **every
  policy has a test file and every message a link here**.

## Adding a type

1. **Find what the worker decodes.** Read the workflow under `service/worker/<name>` in the server for its ID prefix
   and every payload it handles (`payload.Decode`, converter calls, `.Get(&x)`, anything it branches on). Mark each
   one decoded (readable) or passed through (sealed), and cite the file and line above the policy.
2. **Create `wf_<name>.go`** with the policy and its message table, and register it in `policies`.
3. **Run the replay test.** It names every payload the worker decodes that you did not list, and every unlisted
   message. Add each with a comment on what reads it. Never list a position to make a test pass without knowing
   what decodes it.
4. **Write `wf_<name>_test.go`** and list its messages below, each linked to its proto definition.
5. **Run it for real** in the compatibility suite in saas-s2s-proxy, which moves the workflow between a self-hosted
   and a Cloud cluster and back and searches everything the Cloud cluster stored, Postgres included, for the
   customer's data.

Never skip because something looks wrong: return an error and let the encryptor fail the message. Do not set
`DiscardUnknown` when decoding. Seal only through the `Sealer`.

## When an error is encountered

An error ends that call or stream message. The peer gets a generic internal status, and the proxy logs the cause and
counts it in `enc_admin_visit_failures_total`. A replication stream that hits one may end (its recovery is untested).
There is no runtime override: fixing a stalled stream needs a code change and a release. Do not make an error go
away by listing something readable.

| Message | What to do |
|---|---|
| `no encryption policy for system workflow "<id>" in namespace "<ns>"` | Check it is a real server workflow and add a policy. If a user started it, see Known limits |
| `no encryption policy for workflow "<id>" in the system namespace` | Find what created it, and add a policy if it is the server's |
| `<policy> payload: unknown message type "<name>"` | Decide whether the worker decodes it. Add it, with `readable` only if it does, and a test |
| `<policy> payload: decode "<name>": ...` | The proxy's protos are older than the server's, or the payload is corrupt. Update the server module |
| `... holds bytes ... no policy says it holds none` | Decide whether it can hold customer data. If not, list it in `Opaque` with why |
| `sealing left N payload(s) readable` | A bug in a policy. Nothing was sent |

## Every system workflow

From the server at the version in `go.mod` (`v1.32.0`): the per-namespace worker components in `service/worker` and
the workflows the system worker registers. The system namespace (`temporal-system`) is local to a cluster and never
replicates, so only workflows run in **user namespaces** reach a policy.

| Workflow type | Workflow ID | Policy |
|---|---|---|
| `temporal-sys-scheduler-workflow`, and the schedule sentinel `temporal-sys-dummy-workflow` | `temporal-sys-scheduler:<schedule ID>` | scheduler |
| `temporal-sys-worker-deployment-workflow` and `...-version-workflow` | `temporal-sys-worker-deployment...` | worker deployment |
| `temporal-sys-batch-workflow`, `...-protobuf` | the caller's job ID | none. Sealed whole. See Known limits |
| Scanners and other maintenance workflows | `temporal-sys-...`, in the system namespace | system workflow namespace |

Schedules and batches on the CHASM engine are not workflows. Their state is opaque to the proxy and handled by the
existing opaque data controls.

## Message types

Every message type a policy accepts is listed here with a link to its definition, pinned to the versions in `go.mod`
(server `v1.32.0`, API `v1.63.5`). `TestReadmeLinksEveryMessage` fails when a type a policy accepts is missing here,
or its link is not for the pinned version, so a version bump or a new message has to update this section.

### Scheduler

Table `schedulerMessages` in `wf_scheduler.go`. A payload that holds any other type is an error. All of each is
sealed bar the `Payloads` wrapper, which the worker decodes.

| Message |
|---|
| [`temporal.server.api.schedule.v1.StartScheduleArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L88) |
| [`temporal.server.api.schedule.v1.FullUpdateRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L95) |
| [`temporal.server.api.schedule.v1.StartWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L125) |
| [`temporal.server.api.schedule.v1.WatchWorkflowResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L115) |
| [`temporal.server.api.schedule.v1.StartWorkflowResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L131) |
| [`temporal.server.api.schedule.v1.WatchWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L107) |
| [`temporal.server.api.schedule.v1.CancelWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L136) |
| [`temporal.server.api.schedule.v1.TerminateWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L144) |
| [`temporal.api.schedule.v1.SchedulePatch`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/schedule/v1/message.proto#L300) |
| [`temporal.server.api.schedule.v1.NextTimeCache`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L152) |
| [`temporal.api.common.v1.Payloads`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/common/v1/message.proto#L26) |

### Worker deployment

Lists in `wf_worker_deployment.go`: the server's deployment package, and the public API's deployment and compute
packages that it carries. All of each is sealed. A payload that holds any other type is an error.

| Message |
|---|
| [`temporal.server.api.deployment.v1.AddVersionUpdateArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L303) |
| [`temporal.server.api.deployment.v1.CheckTaskQueuesHavePollersActivityArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L479) |
| [`temporal.server.api.deployment.v1.CheckWorkerDeploymentUserDataPropagationRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L381) |
| [`temporal.server.api.deployment.v1.CreateRequestIDQueryResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L336) |
| [`temporal.server.api.deployment.v1.CreateWorkerDeploymentArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L424) |
| [`temporal.server.api.deployment.v1.CreateWorkerDeploymentResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L434) |
| [`temporal.server.api.deployment.v1.CreateWorkerDeploymentVersionArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L439) |
| [`temporal.server.api.deployment.v1.CreateWorkerDeploymentVersionResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L453) |
| [`temporal.server.api.deployment.v1.DeleteDeploymentArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L491) |
| [`temporal.server.api.deployment.v1.DeleteVersionActivityArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L469) |
| [`temporal.server.api.deployment.v1.DeleteVersionArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L456) |
| [`temporal.server.api.deployment.v1.DeleteWorkerControllerInstanceInput`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L590) |
| [`temporal.server.api.deployment.v1.DemoteVersionSignalArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L625) |
| [`temporal.server.api.deployment.v1.DeploymentVersionData`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L27) |
| [`temporal.server.api.deployment.v1.DescribeVersionFromWorkerDeploymentActivityArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L262) |
| [`temporal.server.api.deployment.v1.DescribeVersionFromWorkerDeploymentActivityResult`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L266) |
| [`temporal.server.api.deployment.v1.ForceCANDeploymentSignalArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L609) |
| [`temporal.server.api.deployment.v1.ForceCANVersionSignalArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L616) |
| [`temporal.server.api.deployment.v1.IsVersionMissingTaskQueuesArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L543) |
| [`temporal.server.api.deployment.v1.IsVersionMissingTaskQueuesResult`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L549) |
| [`temporal.server.api.deployment.v1.PropagatingRevisions`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L195) |
| [`temporal.server.api.deployment.v1.PropagationCompletionInfo`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L320) |
| [`temporal.server.api.deployment.v1.QueryDescribeVersionResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L326) |
| [`temporal.server.api.deployment.v1.QueryDescribeWorkerDeploymentResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L331) |
| [`temporal.server.api.deployment.v1.RegisterWorkerInVersionArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L245) |
| [`temporal.server.api.deployment.v1.RegisterWorkerInWorkerDeploymentArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L254) |
| [`temporal.server.api.deployment.v1.SetCurrentVersionArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L409) |
| [`temporal.server.api.deployment.v1.SetCurrentVersionResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L418) |
| [`temporal.server.api.deployment.v1.SetManagerIdentityArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L513) |
| [`temporal.server.api.deployment.v1.SetManagerIdentityResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L522) |
| [`temporal.server.api.deployment.v1.SetRampingVersionArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L503) |
| [`temporal.server.api.deployment.v1.SetRampingVersionResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L496) |
| [`temporal.server.api.deployment.v1.StartWorkerDeploymentRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L342) |
| [`temporal.server.api.deployment.v1.StartWorkerDeploymentVersionRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L348) |
| [`temporal.server.api.deployment.v1.SyncDeploymentVersionUserDataRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L357) |
| [`temporal.server.api.deployment.v1.SyncDeploymentVersionUserDataResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L376) |
| [`temporal.server.api.deployment.v1.SyncDrainageInfoSignalArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L309) |
| [`temporal.server.api.deployment.v1.SyncDrainageStatusSignalArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L314) |
| [`temporal.server.api.deployment.v1.SyncUnversionedRampActivityArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L386) |
| [`temporal.server.api.deployment.v1.SyncUnversionedRampActivityResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L392) |
| [`temporal.server.api.deployment.v1.SyncVersionStateActivityArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L528) |
| [`temporal.server.api.deployment.v1.SyncVersionStateActivityResult`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L537) |
| [`temporal.server.api.deployment.v1.SyncVersionStateResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L296) |
| [`temporal.server.api.deployment.v1.SyncVersionStateUpdateArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L272) |
| [`temporal.server.api.deployment.v1.TaskQueueVersionData`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L159) |
| [`temporal.server.api.deployment.v1.UpdateComputeConfigArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L596) |
| [`temporal.server.api.deployment.v1.UpdateComputeConfigResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L606) |
| [`temporal.server.api.deployment.v1.UpdateVersionMetadataArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L397) |
| [`temporal.server.api.deployment.v1.UpdateVersionMetadataResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L404) |
| [`temporal.server.api.deployment.v1.UpdateWorkerControllerInstanceInput`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L581) |
| [`temporal.server.api.deployment.v1.ValidateWorkerControllerInstanceSpecInput`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L575) |
| [`temporal.server.api.deployment.v1.VersionLocalState`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L74) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentLocalState`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L177) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentSummary`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L564) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentVersion`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L16) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentVersionData`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L56) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentVersionSummary`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L199) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentVersionWorkflowArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L162) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentWorkflowArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L169) |
| [`temporal.server.api.deployment.v1.WorkerDeploymentWorkflowMemo`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/deployment/v1/message.proto#L554) |
| [`temporal.api.deployment.v1.WorkerDeploymentOptions`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L21) |
| [`temporal.api.deployment.v1.Deployment`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L37) |
| [`temporal.api.deployment.v1.DeploymentInfo`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L53) |
| [`temporal.api.deployment.v1.UpdateDeploymentMetadata`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L73) |
| [`temporal.api.deployment.v1.DeploymentListInfo`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L82) |
| [`temporal.api.deployment.v1.WorkerDeploymentVersionInfo`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L96) |
| [`temporal.api.deployment.v1.VersionDrainageInfo`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L177) |
| [`temporal.api.deployment.v1.ComputeStatus`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L188) |
| [`temporal.api.deployment.v1.WorkerDeploymentInfo`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L209) |
| [`temporal.api.deployment.v1.WorkerDeploymentVersion`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L283) |
| [`temporal.api.deployment.v1.VersionMetadata`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L294) |
| [`temporal.api.deployment.v1.RoutingConfig`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L299) |
| [`temporal.api.deployment.v1.InheritedAutoUpgradeInfo`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/deployment/v1/message.proto#L338) |
| [`temporal.api.compute.v1.ComputeConfigScalingGroup`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/config.proto#L17) |
| [`temporal.api.compute.v1.ComputeConfig`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/config.proto#L35) |
| [`temporal.api.compute.v1.ComputeConfigScalingGroupUpdate`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/config.proto#L47) |
| [`temporal.api.compute.v1.ComputeConfigSummary`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/config.proto#L61) |
| [`temporal.api.compute.v1.ComputeConfigScalingGroupSummary`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/config.proto#L65) |
| [`temporal.api.compute.v1.ComputeProvider`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/provider.proto#L19) |
| [`temporal.api.compute.v1.ComputeScaler`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/compute/v1/scaler.proto#L16) |

### System workflow namespace

No message table. Payloads of `temporal-sys-` workflows in the system namespace are left as they are, and any other
workflow there is an error.

## Observability

`enc_system_workflow_payloads_total{policy,direction,namespace_id}` counts payload groups a policy handled. A
namespace that should not have system workflows showing up here is worth a look.


## Known limits

- **IDs are forgeable.** A user can start a workflow whose ID begins `temporal-sys-` (confirmed against a dev
  server, 1.30). A forged ID gets the policy's readable positions, so it can leave a payload readable in those
  positions only. A forged unlisted `temporal-sys-` ID makes replication of that message fail.
- **Failures are sealed only where the customer turns failure encoding on**, as for every workflow.
- **Search attributes stay readable**, as for every workflow, since the server indexes them.
- **Readable positions are positions, not values.** A marker's non-proto payloads, an activity's non-proto results
  and the signals the server sends are readable. Nothing the customer supplies is meant to travel there.
- **Batch is not handled.** Its workflow IDs are chosen by the caller, so no prefix matches it and it is sealed
  whole. Its worker decodes its input, so a batch still running when the standby cluster takes over cannot be read
  there.
- **The system namespace policy has no message table.** It leaves everything in server workflows as is, since they
  never replicate.
- **A pause note holds the failure message.** With pause-on-failure the scheduler's worker copies the watched
  workflow's failure message into the schedule's notes, which the proxy cannot seal.
- **No configuration.** Policies apply whenever encryption is on.
