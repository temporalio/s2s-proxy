# syswf

Workflows the Temporal server owns (schedules, worker deployments) are run by the server's **system worker**,
which has no access to the encryption codec. A payload it decodes therefore has to stay readable on the cluster
it runs on, or replay breaks. Everything else a system workflow holds is the customer's, or may be, and is sealed.

The package fails closed, in both directions. A payload or failure nobody listed as readable is sealed, so a field
forgotten here makes a replay fail loudly. Customer data cannot be left in the clear by omission. Anything the
package does not recognise is an error, the call or stream message fails, and nothing is sent to the peer.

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

- `Prefix` is the start of the workflow IDs it claims. `Name` labels it in errors, logs and the metric.
- `Messages` is every proto message its payloads may hold. Each is decoded, and **every payload and failure
  in it is sealed**, found by walking its descriptor. A message not listed is an error. A message entry sets
  `readable` when its worker decodes the whole message, so none of it is sealed.
- `Readable` is every position outside those messages whose payloads stay readable, with what reads it. It names
  the parent message and, for a map such as a memo, the key.
- `Opaque` lists the `bytes` fields that hold no customer data, each with why. The walk cannot look inside one.

Matching is by workflow ID only. See Known limits.

## How a payload reaches a policy

1. The generated admin visitor (`interceptor/admin_payloads_gen.go`) puts the namespace ID and the workflow ID of
   the message being visited on the context. A reply that names no execution, such as raw history, takes the
   workflow ID of its request (`requestedWorkflowID`).
2. `systemWorkflowPayloads` in `interceptor/admin_system_workflows.go` wraps the payload visitor. It calls
   `syswf.For` with that identity.
3. `For` returns a policy, `nil` for an ordinary workflow (sealed whole, as before), or an error.
4. The policy seals through a `Sealer`, which is the encryptor's own work: keys, namespace binding and metrics
   stay the encryptor's. It walks messages itself, because the proxy library's walker reaches nothing inside a
   server-internal message such as a schedule's.
5. After sealing, the policy checks that every payload it did not list as readable is sealed, and fails the
   message if one is not. This is a second look at the result, so a mistake in the first cannot become a leak.
6. Opening runs the same path in reverse. It must be the exact inverse.

## Fail-closed controls

| Control | Where | What it guarantees |
|---|---|---|
| Seal by default | `Policy.Payload`, `Sealer.walk` | A field nobody listed is sealed, new fields included |
| Check after sealing | `Sealer.requireSealed` | A payload left readable fails the message |
| Unclaimed `temporal-sys-` ID is an error | `For` | A new server workflow is never sent unreviewed |
| Unclaimed workflow in the system namespace is an error | `For` | Nothing unknown hides in the namespace the server owns |
| Message tables | `Policy.Payload` | A payload naming an unlisted message type is an error |
| Decode failure is an error | `Policy.Payload` | A message newer than this proxy knows, or garbage, never passes |
| Unclassified `bytes` | `Sealer.walk`, test | A `bytes` field not listed in `Opaque` stops the walk, at build time and at run time |
| `Any` | `Sealer.walk` | A message holding an `Any` is an error, since it cannot be searched |
| Explicit message lists | `registeredMessages`, tests | No package wildcards. A server upgrade that adds a message fails a test |
| Errors are marked `VisitError` | `systemWorkflowPayloads` | The peer sees a generic status. The full cause is logged locally |

The tests below turn every class of mistake found so far into a build failure.

## Tests that guard it

- **Replay the server's own histories, sealed.** `interceptor/system_workflow_replay_test.go` takes the histories
  the server keeps to test its schedulers and deployments, plants canaries where a customer's data sits, puts
  them through the encryptor as a system workflow's, and replays the result with the server's own workflow code
  and no codec. It requires that the history replays, that no canary is left readable, that opening what was
  sealed gives the history back, and that the same history sealed as an ordinary workflow's does not replay, so
  the replay could notice a payload left sealed. This is what finds a payload the worker decodes that nobody
  listed, and a seal that its opening does not undo.
- **Canaries by descriptor.** `canary_test.go` fills every payload and failure a table message can reach, by its
  descriptor, seals it, and searches the wire form for any canary left, with no walker involved. A field added to
  the server's proto is covered without anyone listing it.
- **No unclassified `bytes`.** `TestPolicyMessagesHoldNoUnclassifiedOpaqueField` refuses any `bytes` or `Any`
  field a table message reaches that the policy has not classified.
- **A shared suite.** `TestPolicies` holds every registered policy to the same checks: it claims its own prefix,
  an unknown or undecodable message is an error, and a plain value is sealed unless a position names it.
- **Lists match the registry.** The deployment lists are compared with the proto registry, so a server upgrade
  that adds a message has to decide.
- **Every policy has a test file and every message a link.** `TestEveryPolicyHasATestFile`,
  `TestReadmeLinksEveryMessage`.

## Adding a type

1. **Find out what the worker decodes.** Read the workflow's source under `service/worker/<name>` in the server
   for its workflow ID prefix and every payload it handles. Mark each one **decoded** (readable) or **passed
   through** (sealed). Look for `payload.Decode`, `converter` calls, `.Get(&x)` on a result, and any field the code
   branches on. Cite the file and line in the comment above the policy.
2. **Create `wf_<name>.go`** with a `Policy` and its message table. List the messages its payloads may hold, and
   what the worker decodes under `Readable`.
3. **Register it** in the `policies` slice in `syswf.go`.
4. **Run the replay test.** It will show every payload the worker decodes that you did not list, and every message
   not in the table. Add each with a comment on what reads it. Do not list a position to make a test pass without
   knowing what decodes it.
5. **Write `wf_<name>_test.go`** and list its messages in Message types below, each linked to its proto
   definition. `TestEveryPolicyHasATestFile` and `TestReadmeLinksEveryMessage` fail without them.
6. **Run it for real** in the compatibility suite in saas-s2s-proxy, which moves the workflow between a self-hosted
   and a Cloud cluster and back and searches what the Cloud cluster stored for the customer's data.

## Rules for policies

- Never decide to skip because something looks wrong. If a payload is unexpected, return an error.
- Do not catch, log and continue. Return the error and let the encryptor fail the message.
- Do not set `DiscardUnknown` when decoding. Dropping unknown fields on re-encode corrupts the message.
- Seal only through the `Sealer`. It is the encryptor's work.
- A position is readable only when the worker decodes it. When unsure, leave it sealed and let the replay say.
- Treat opening as seriously as sealing.

## When an error is encountered

An error from a policy ends that call or stream message. The peer gets a generic internal status and the proxy logs
the full cause (`visitErrorObserver`, throttled to one line per second), and counts it in
`enc_admin_visit_failures_total` by method. A replication stream that hits one may end (how it recovers is untested).

| Message | Meaning | What to do |
|---|---|---|
| `no encryption policy for system workflow "<id>" in namespace "<ns>"` | A `temporal-sys-` workflow nothing claims | Check whether it is a real server workflow. If so, add a policy. If a user started it, see Known limits |
| `no encryption policy for workflow "<id>" in the system namespace` | An unprefixed workflow in the system namespace | Find what created it. Add a policy if it is the server's |
| `<policy> payload: unknown message type "<name>"` | The server started using a message the table does not list | Decide whether its worker decodes it. Add it, with `readable` only if the worker decodes it, and a test, and release |
| `<policy> payload: decode "<name>": ...` | The proxy's compiled protos are older than the server's, or the payload is corrupt | Update the server module the proxy builds against. Do not relax decoding |
| `... holds bytes ... no policy says it holds none` | A message carries a `bytes` field nobody classified | Decide whether it can hold customer data. If not, list it in `Opaque` with why |
| `sealing left N payload(s) readable` | The policy's own check failed | A bug. Nothing was sent. Reproduce with the logged workflow ID |

There is no runtime override. Fixing a stalled stream today needs a code change and a release. Do not make an error
go away by listing something readable or skipping a check.

## Every system workflow

Enumerated from the server at the version in `go.mod` (`v1.32.0`) by reading the per-namespace worker components
(`perNamespaceWorkerComponent` in `service/worker`) and the workflows the system worker registers.

The system namespace (`temporal-system`) is local to a cluster (`IsGlobalNamespace: false` in
`InitializeSystemNamespaces`), so its workflows are never replicated through the proxy. Only the workflows the system
worker runs in **user namespaces** reach a policy in practice.

| Workflow type | Workflow ID | Runs in | Replicated | Policy |
|---|---|---|---|---|
| `temporal-sys-scheduler-workflow` | `temporal-sys-scheduler:<schedule ID>` | user namespace | yes | scheduler |
| `temporal-sys-dummy-workflow` (schedule sentinel) | `temporal-sys-scheduler:<schedule ID>` | user namespace | yes | scheduler (it holds no payloads) |
| `temporal-sys-worker-deployment-workflow` | `temporal-sys-worker-deployment...` | user namespace | yes | worker deployment |
| `temporal-sys-worker-deployment-version-workflow` | `temporal-sys-worker-deployment-version...` | user namespace | yes | worker deployment |
| `temporal-sys-batch-workflow`, `temporal-sys-batch-workflow-protobuf` | the caller's job ID | user namespace | yes | none. Sealed whole. See Known limits |
| Scanners and other server maintenance workflows | `temporal-sys-...` | system namespace | no | system workflow namespace |

Schedules and batches that use the CHASM engine are not workflows. Their state is opaque to the proxy and handled by
the existing opaque data controls.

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

- `enc_system_workflow_payloads_total{policy,direction,namespace_id}` counts payload groups a policy handled
  instead of sealing whole. A namespace that should not have system workflows showing up here is worth looking at.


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
