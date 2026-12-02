# syswf

Workflows the Temporal server owns (schedules, worker deployments, its own scanners) are run by the
server's **system worker**, which has no access to the encryption codec. A payload it decodes or
inspects therefore has to stay plaintext on the cluster it runs on, or replay breaks. Sealing every
payload, as the admin encryptor does for ordinary workflows, is not an option for these.

Each known type is a **policy**, a `Policy` value declared in its own `wf_*.go` file, saying exactly
what is sealed and what is left alone. Only data the workflow passes through without ever decoding it,
such as the input a schedule starts workflows with, may be sealed.

The package fails closed. Anything it does not recognise is an error, the call or stream message
fails, and nothing is sent to the peer.

## The two ways to get it wrong

| Mistake | Effect | How it shows |
|---|---|---|
| Sealing a field the system worker reads | The workflow cannot replay | Loudly, as a failed or stuck workflow |
| Leaving user data readable | The user's data leaves unsealed | Silently |

Fail-closed means an unknown shape is an error, never a guess in either direction. The tests below
guard the first mistake, and short, reviewed field lists guard the second.

## How a payload reaches a policy

1. The generated admin visitor (`interceptor/admin_payloads_gen.go`) puts the namespace ID and the
   workflow ID of the message being visited on the context. A reply that names no execution, such as
   raw history, takes the workflow ID of its request (`requestedWorkflowID` in
   `interceptor/admin_encryptor.go`). Without it the events of a system workflow would be sealed,
   and its worker would panic reading them. The compatibility suite in saas-s2s-proxy found this.
2. `systemWorkflowPayloads` in `interceptor/admin_system_workflows.go` wraps the payload visitor. It
   calls `syswf.For` with that identity.
3. `For` returns a policy, `nil` for an ordinary workflow (sealed whole, as before), or an error.
4. The policy handles each payload in place. It seals through `Payload.Visit`, which runs the
   encryptor's own visitor, so keys, namespace binding and metrics are the encryptor's, never the
   policy's.
5. Opening runs the same path with `Payload.Open` set. It must be the exact inverse of sealing.

Matching is by workflow ID only. See Known limits.

## A policy

```go
var scheduler = &Policy{
	Name:     "scheduler",
	Prefix:   primitives.ScheduleWorkflowIDPrefix,
	Messages: schedulerMessages,
}
```

- `Name` labels the policy in errors, logs and the metric.
- `Prefix` is the start of the workflow IDs it claims, and is never empty.
- `Namespace`, optional, limits it to one namespace ID.
- `Messages` is every message type its payloads may hold, and what to seal in each. Nil leaves every
  payload as it is. A payload naming a type not listed is an error.
- `UserMemo`, optional, says the workflow's memo is the user's: every entry is sealed whole, except
  those in `ServerMemo`, which the server reads and which are handled like any other payload. The
  memo key comes from the generated visitor for a memo in a server-internal message, and from a
  snapshot taken before the visit for a memo in a public one, whose entries are visited concurrently.

## Fail-closed controls

| Control | Where | What it guarantees |
|---|---|---|
| Unclaimed `temporal-sys-` ID is an error | `For` | A new server workflow type is never sent unreviewed |
| Any unclaimed workflow in the system namespace is an error | `For` | Nothing unknown hides in the namespace the server owns |
| Message tables | `messages.payload` | A payload naming a message type not in the table is an error |
| Decode failure is an error | `messages.payload` | A message newer than this proxy knows, or garbage, is never passed through |
| Byte-for-byte when no user data | `messages.payload` | A message with no `userData` is never re-encoded, so no field is dropped |
| Only user data is sealed | `message.userData` | The policy lists what to seal. Everything else stays as it was |
| Explicit lists | `registeredMessages` | No package wildcards. A server upgrade that adds a message fails a test |
| Errors are marked `VisitError` | `systemWorkflowPayloads` | The peer sees only a generic status. The full cause is logged locally |
| Shared suite | `TestPolicies` | Every registered policy gets the same checks, with no test to forget |
| Worker view | `requireOnlyUserDataChanges` | A sealed payload differs from the original only in its user data |

Two cases pass without a table check: a payload that is not a proto message (a time or an ID), and
every payload of the system namespace policy. Both are deliberate, and both are listed under Known
limits.

## Adding a type

1. **Find out what the workflow reads.** Read its worker source under `service/worker/<name>` in the
   server for its workflow ID prefix and every payload it handles: workflow input, signals, updates,
   activity arguments and results, memo, and failures. Mark each one **decoded** (the worker reads
   it, so it stays plaintext) or **passed through** (copied on without decoding, so it may be
   sealed). Look for `payload.Decode`, `converter` calls, `.Get(&x)` on a result, and any field the
   code branches on. Keep the file and line of what you found in the comment above the policy.
2. **Create `wf_<name>.go`** with a `Policy` declaration, and its message table beside it.
   - `Prefix` is the server's own constant for the ID where one exists.
   - It must not overlap another policy's prefix. The first match in `policies` wins, and
     `TestPolicies` checks that each policy is the one that claims its own prefix.
3. **Fill in the messages.**
   - Messages with pass-through user data: a `messages{...}` map, as in `wf_scheduler.go`. Each entry
     has `new` and a `userData` function returning the pass-through parts to seal: public API
     messages, such as a schedule action or a failure, every payload in which is sealed. Sealing a
     payload never touches a failure's message or stack trace.
   - A bare `temporal.api.common.v1.Payloads` is how the SDK stores a side effect's result, which the
     worker decodes on replay. List it with no `userData`. User data never comes bare.
   - Messages with nothing to seal: `registeredMessages(names...)` with an explicit list, as in
     `wf_worker_deployment.go`. Never a package prefix.
   - A workflow with no proto messages at all: leave `Messages` nil, and say why in the comment.
4. **Register it** in the `policies` slice in `syswf.go`.
5. **Write the tests** in a paired `wf_<name>_test.go` (see Testing). `TestEveryPolicyHasATestFile`
   fails for a `wf_*.go` without one.
6. **List its messages** in Message types below, each linked to its proto definition.
   `TestReadmeLinksEveryMessage` fails for a message a policy accepts that is not linked.
7. **Run it for real** (see Verifying).

## Rules for policies

- Never decide to skip because something looks wrong. If a payload is unexpected, return an error.
- Do not catch, log and continue. Return the error and let the encryptor fail the message.
- Do not set `DiscardUnknown` when decoding. Dropping unknown fields on re-encode corrupts the
  message the server reads.
- Do not seal by any means other than `Payload.Visit`.
- Never seal a field the worker decodes. When unsure, leave it readable and say so in the comment.
- Treat opening as seriously as sealing. A payload a peer sealed whole must still open under a policy
  that seals nothing.
- Keep `userData` functions to field getters. They run on every payload.

## When an error is encountered

An error from a policy ends that call or stream message. The peer gets a generic internal status and
the proxy logs the full cause (`visitErrorObserver`, throttled to one line per second), and counts it
in `enc_admin_visit_failures_total` by method. A replication stream that hits one may end (how it
recovers is untested).

| Message | Meaning | What to do |
|---|---|---|
| `no encryption policy for system workflow "<id>" in namespace "<ns>"` | A `temporal-sys-` workflow nothing claims | Check whether it is a real server workflow. If so, add a policy. If a user started it, see Known limits |
| `no encryption policy for workflow "<id>" in the system namespace` | An unprefixed workflow in the system namespace | Find what created it. Add a policy if it is the server's. Do not widen the system namespace policy to hide it |
| `<policy> payload: unknown message type "<name>"` | The server started using a message the table does not list | Decide whether the worker decodes it and whether it holds user data. Add it to the table accordingly, add a test, release |
| `<policy> payload: decode "<name>": ...` | The proxy's compiled protos are older than the server's, or the payload is corrupt | Update the server module the proxy builds against. Do not relax decoding |
| `<policy> payload: encode "<name>": ...` | Re-encoding failed after sealing | Treat as a bug. Nothing was sent. Reproduce with the logged workflow ID |

There is no runtime override. Fixing a stalled stream today needs a code change and a release. Do not
make the error go away by skipping the check or sealing nothing.

## Testing

`TestPolicies` runs `requirePolicyFailsClosed` over every policy in `policies`, so a new one is
checked without extra code: it claims its own prefix and nothing earlier does, a plain value is not
sealed and still opens, an unknown or empty message type is an error, a message with no user data is
left byte for byte, an undecodable payload is an error, and every table key is the message's own name.

For every new policy, its `wf_<name>_test.go` adds:

- A row in `TestFor` for its ID, and one for a near miss that must not match.
- For each message with user data, `requireOnlyUserDataChanges`: seal a sample that sets the fields
  the worker reads, and require that the sealed message differs from the original only in its user
  data. This is what catches a sealed field the worker needs.
- That a sealing error from the encryptor is returned, not swallowed.
- If it uses `registeredMessages`, a test that the list equals the registry's messages for that
  package, as `TestDeploymentMessagesAreTheServers` does, so a server upgrade has to decide.
- If it seals user data, an end to end round trip in `interceptor/admin_encryptor_test.go`, as
  `TestAdminEncryptorSealsSchedulerUserDataOnly` does: user data sealed on the wire, the rest
  readable, and the original restored on open.

## Verifying against a real run

Unit tests use payloads built by hand. Before relying on a policy, replicate a real workflow of the
type through two proxied clusters and confirm the peer replays it. Check the
`enc_system_workflow_payloads_total` metric moved for that policy, and that no
`enc_admin_visit_failures_total` was recorded. An error here is the table missing a message the
server really sends, and a stuck workflow is a field sealed that the worker reads.

## Every system workflow

Enumerated from the server at the version in `go.mod` (`v1.32.0`) by reading the per-namespace worker
components (`perNamespaceWorkerComponent` in `service/worker`) and the workflows the system worker
registers. Rerun this when the server version changes.

The system namespace (`temporal-system`) is local to a cluster (`IsGlobalNamespace: false` in
`InitializeSystemNamespaces`), so its workflows are never replicated through the proxy. Only the
workflows the system worker runs in **user namespaces** reach a policy in practice.

| Workflow type | Workflow ID | Runs in | Replicated | Policy |
|---|---|---|---|---|
| `temporal-sys-scheduler-workflow` | `temporal-sys-scheduler:<schedule ID>` | user namespace | yes | scheduler |
| `temporal-sys-dummy-workflow` (schedule sentinel) | `temporal-sys-scheduler:<schedule ID>` | user namespace | yes | scheduler (it holds no payloads) |
| `temporal-sys-worker-deployment-workflow` | `temporal-sys-worker-deployment...` | user namespace | yes | worker deployment |
| `temporal-sys-worker-deployment-version-workflow` | `temporal-sys-worker-deployment-version...` | user namespace | yes | worker deployment |
| `temporal-sys-batch-workflow`, `temporal-sys-batch-workflow-protobuf` | the caller's job ID | user namespace | yes | none. Sealed whole. See Known limits |
| Scanners: `tq`, `history`, `executions`, `build-id-scavenger`, three `schedule-invariants` | fixed `temporal-sys-...` IDs | system namespace | no | system workflow namespace |
| Delete namespace, delete executions, reclaim namespace resources, add search attributes, DLQ, parent close policy, migration | not checked | system namespace | no | system workflow namespace |

Schedules and batches that use the CHASM engine are not workflows. Their state is opaque to the proxy
and handled by the existing opaque data controls.

## Message types

Every message type a policy accepts is listed here with a link to its definition, pinned to the
versions in `go.mod` (server `v1.32.0`, API `v1.63.5`). `TestReadmeLinksEveryMessage` fails when a
type a policy accepts is missing here, or its link is not for the pinned version, so a version bump
or a new message has to update this section. Find a definition line with
`grep -n "^message <Name> {" <file>` in the module cache.

### Scheduler

Table `schedulerMessages` in `wf_scheduler.go`. A payload that holds any other type is an error.
Its memo is the user's, apart from `ScheduleInfo`, so every other entry is sealed whole.

| Message | What is sealed |
|---|---|
| [`temporal.server.api.schedule.v1.StartScheduleArgs`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L88) | the schedule action (input, memo, header, user metadata), the last completion result, and the continued failure's payloads |
| [`temporal.server.api.schedule.v1.FullUpdateRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L95) | the schedule action (input, memo, header, user metadata) |
| [`temporal.server.api.schedule.v1.StartWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L125) | every payload of the start request |
| [`temporal.server.api.schedule.v1.WatchWorkflowResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L115) | the workflow result, or the failure's payloads |
| [`temporal.server.api.schedule.v1.StartWorkflowResponse`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L131) | none |
| [`temporal.server.api.schedule.v1.WatchWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L107) | none |
| [`temporal.server.api.schedule.v1.CancelWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L136) | none |
| [`temporal.server.api.schedule.v1.TerminateWorkflowRequest`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L144) | none |
| [`temporal.api.schedule.v1.SchedulePatch`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/schedule/v1/message.proto#L300) | none |
| [`temporal.server.api.schedule.v1.NextTimeCache`](https://github.com/temporalio/temporal/blob/v1.32.0/proto/internal/temporal/server/api/schedule/v1/message.proto#L152) | none. The scheduler caches its next fire times in a marker |
| [`temporal.api.common.v1.Payloads`](https://github.com/temporalio/api/blob/v1.63.5/temporal/api/common/v1/message.proto#L26) | none. The SDK stores side effect results this way, such as the scheduler's tweakables, which its worker decodes on replay |

### Worker deployment

List `deploymentMessageNames` in `wf_worker_deployment.go`, every top-level message of
`temporal.server.api.deployment.v1`. None is sealed. A payload that holds any other type is an error.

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

### System workflow namespace

No message table. Payloads of `temporal-sys-` workflows in the system namespace are left as they
are, and any other workflow there is an error.


## Observability

- `enc_system_workflow_payloads_total{policy,direction,namespace_id}` counts payload groups a policy
  handled instead of sealing whole. A namespace that should not have system workflows showing up here
  is worth looking at.
- The proxy logs each handled workflow ID, throttled.

## Known limits

- **IDs are forgeable.** A user can start a workflow whose ID begins `temporal-sys-` (confirmed
  against a dev server, 1.30). Start events are forgeable too. A forged `temporal-sys-worker-deployment`
  workflow has its payloads left unsealed. A forged unlisted `temporal-sys-` ID makes replication of
  that message fail.
- **Failure text is not sealed for any policy.** The failure visitor leaves a matched workflow's
  failure messages and stack traces as they are. The scheduler reads a watched workflow's failure
  message when a schedule pauses on failure. A failure's payloads, its details, are sealed where a
  policy lists the failure as user data.
- **Plain payloads pass.** A non-proto payload in a matched workflow is not checked.
- **The system namespace policy has no message table.** It leaves everything in server workflows as is.
- **Worker deployment version metadata** is user data in messages the policy leaves unsealed.
- **Batch is not handled.** Its workflow IDs are chosen by the caller, so no prefix matches it and it
  is sealed whole. Its worker decodes its input, so a batch that is still running when the standby
  cluster takes over cannot be read there. Matching it would need the start event, which is the
  run tracking that was tried and removed.
- **No configuration.** Policies apply whenever encryption is on.
