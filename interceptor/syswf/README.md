# syswf

Workflows the Temporal server owns (schedules, worker deployments, its own scanners) are replayed by
the server itself, which reads their payloads. Sealing every payload, as the admin encryptor does for
ordinary workflows, can break them. Each known type therefore has a **policy** in its own `wf_*.go`
file that says exactly what is sealed and what is left alone.

The package fails closed. Anything it does not recognise is an error, the call or stream message
fails, and nothing is sent to the peer.

## How a payload reaches a policy

1. The generated admin visitor (`interceptor/admin_payloads_gen.go`) puts the namespace ID and the
   workflow ID of the message being visited on the context.
2. `systemWorkflowPayloads` in `interceptor/admin_encryptor.go` wraps the payload visitor. It calls
   `syswf.For` with that identity.
3. `For` returns a policy, `nil` for an ordinary workflow (sealed whole, as before), or an error.
4. A policy handles each payload in place. It seals through `Payload.Visit`, which runs the encryptor's
   own visitor, so keys, namespace binding and metrics are the encryptor's, never the policy's.
5. Opening runs the same path with `Payload.Open` set. It must be the exact inverse of sealing.

Matching is by workflow ID only. Run tracking was tried and removed. See Known limits.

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

Two cases pass without a table check: a payload that is not a proto message (a time or an ID), and
every payload of the system namespace policy. Both are deliberate, and both are listed under Known
limits.

## Adding a type

1. **Find out what the workflow does.** Read the server source for its workflow ID prefix, the
   messages it puts in payloads (workflow input, signals, updates, activity arguments and results),
   and which of them contain user data. The proto packages and the `service/worker/<name>` directory
   are the places to start.
2. **Create `wf_<name>.go`** with a struct and three methods:
   - `Name()` is a short stable label. It is used in errors, logs and as a metric label.
   - `Match(ExecutionInfo) bool` is a workflow ID prefix test and nothing else. Use the server's own
     constant for the prefix where one exists. It must not match more than the type, and it must not
     overlap another policy, since the first match in `policies` wins.
   - `Payload(Payload) error` handles one payload, in place.
3. **Choose how its payloads are handled.**
   - Messages with user data to seal: a `messages{...}` map, as in `wf_scheduler.go`. Each entry has
     `new` and a `userData` function returning the parts to seal.
   - Messages with nothing to seal: `registeredMessages(names...)` with an explicit list, as in
     `wf_worker_deployment.go`. Never a package prefix.
   - Whole payloads sealed or left alone with no message table: `sealWhole` or `leaveAsIs`. Use these
     only when the type has no proto messages, and say why in the comment.
4. **Register it** in the `policies` slice in `syswf.go`. Put narrower policies before broader ones.
5. **Write the tests** (see Testing). A policy without them is not done.
6. **Run it for real** (see Verifying).

## Rules for policies

- Never decide to skip because something looks wrong. If a payload is unexpected, return an error.
- Do not catch, log and continue. Return the error and let the encryptor fail the message.
- Do not set `DiscardUnknown` when decoding. Dropping unknown fields on re-encode corrupts the
  message the server reads.
- Do not seal by any means other than `Payload.Visit`.
- Treat opening as seriously as sealing. A payload a peer sealed whole must still open under a policy
  that seals nothing, which is what `leaveAsIs` does.
- Keep `userData` functions to field getters. They run on every payload.

## When an error is encountered

An error from a policy ends that call or stream message. The peer gets a generic internal status and
the proxy logs the full cause (`visitErrorObserver`, throttled to one line per second), and counts it
in `enc_admin_visit_failures_total` by method. A replication stream that hits one may end, (how it recovers is untested).

| Message | Meaning | What to do |
|---|---|---|
| `no encryption policy for system workflow "<id>" in namespace "<ns>"` | A `temporal-sys-` workflow nothing claims | Check whether it is a real server workflow. If so, add a policy. If a user started it, see Known limits |
| `no encryption policy for workflow "<id>" in the system namespace` | An unprefixed workflow in the system namespace | Find what created it. Add a policy if it is the server's. Do not widen the system namespace policy to hide it |
| `<policy> payload: unknown message type "<name>"` | The server started using a message the table does not list | Decide whether it holds user data. Add it to the table with `userData`, or to the explicit list if it holds none. Add a test, release |
| `<policy> payload: decode "<name>": ...` | The proxy's compiled protos are older than the server's, or the payload is corrupt | Update the server module the proxy builds against. Do not relax decoding |
| `... encode "<name>": ...` | Re-encoding failed after sealing | Treat as a bug. Nothing was sent. Reproduce with the logged workflow ID |

There is no runtime override. Fixing a stalled stream today needs a code change and a release. Do not
make the error go away by skipping the check or sealing nothing.

## Testing

For every new policy:

- A row in `TestFor` for its ID, and one for a near-miss that must not match.
- A policy test with a known message, an unknown message name (error), an undecodable payload (error),
  a plain non-proto payload (passes), and, where there is no user data, proof the bytes are unchanged.
- If it uses `registeredMessages`, a test that the list equals the registry's messages for that
  package, as `TestDeploymentMessagesAreTheServers` does, so a server upgrade has to decide.
- If it has a `userData` function, a seal and open round trip through
  `TestAdminEncryptorSealsSchedulerUserDataOnly`'s pattern in `interceptor/admin_encryptor_test.go`:
  user data sealed on the wire, the rest readable, and the original restored on open.

## Verifying against a real run

Unit tests use payloads built by hand. Before relying on a policy, replicate a real workflow of the
type through two proxied clusters and confirm the peer replays it. Check the
`enc_system_workflow_payloads_total` metric moved for that policy, and that no
`enc_admin_visit_failures_total` was recorded. An error here is the table missing a message the
server really sends.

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
- **Failures are skipped for every policy.** The failure visitor leaves any matched workflow's
  failures unsealed. It is not table driven.
- **Plain payloads pass.** A non-proto payload in a matched workflow is not checked.
- **The system namespace policy has no message table.** It leaves everything in server workflows as is.
- **Worker deployment version metadata** is user data in messages the policy leaves unsealed.
- **Batch is not handled.** Its workflow IDs are chosen by the caller, so it is sealed whole.
- **No configuration.** Policies apply whenever encryption is on.
