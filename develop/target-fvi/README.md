# Target FVI namespace handover prototype

This opt-in prototype rewrites namespace metadata at the proxy boundary. It does not change Temporal server code or existing workflow history. It is intended for local validation, not production rollout.

The proxy handles both `GetNamespaceReplicationMessages` and `GetNamespace` so namespace polling and eager refresh expose the same cutover version. The current namespace version and relevant failover-history entries are mapped together. Matching uses the namespace and active-cluster names returned by the upstream server, before response translation.

## Configuration

For a single TCP proxy whose local cluster is S (IFV 1, FVI 7) and remote cluster is C (IFV 2, FVI 10):

```yaml
clusterConnections:
  - name: target-fvi
    local:
      connectionType: tcp
      tcpClient:
        address: 127.0.0.1:7233
      tcpServer:
        address: 127.0.0.1:38233
    remote:
      connectionType: tcp
      tcpClient:
        address: 127.0.0.1:8233
      tcpServer:
        address: 127.0.0.1:37233
    failoverVersionIncrementTranslation:
      local: 10
      remote: 7
    namespaceFailoverVersionRewrite:
      inbound:
        - namespace: fvi-validation
          targetCluster: cluster-fvi-c
          sourceInitialFailoverVersion: 1
          sourceIncrement: 7
          targetInitialFailoverVersion: 2
          targetIncrement: 10
          minVersion: 9
      outbound:
        - namespace: fvi-validation
          targetCluster: cluster-fvi-s
          sourceInitialFailoverVersion: 2
          sourceIncrement: 10
          targetInitialFailoverVersion: 1
          targetIncrement: 7
          minVersion: 21
```

The existing FVI translation fields change `DescribeCluster` responses so the clusters can connect despite unequal increments. The new fields change namespace metadata only. Other namespaces and active owners are unaffected. Use a migration-specific namespace/epoch scope; the local fixture uses `minVersion: 1` to seed its initial epochs automatically.

For a matching source-generated target epoch, choose the next target-owned version above the incoming version, skipping candidates that identify the source as self (a bounded loop; one skip always suffices for two clusters). Native target epochs are left unchanged, making reads and replays idempotent. Source-authored historical epochs are preserved.

## Why it works

Each cluster interprets every version with its own increment: it owns `v` when `v % FVI == IFV`. Temporal derives namespace activeness from the replication config, compares versions numerically, and otherwise only asks "is this version mine?". An unknown owner is fine. The scheme therefore needs three properties:

1. **Increasing across clusters.** Each new active cluster writes above every version any cluster has used. The rewrite only raises versions, and handovers start on the active cluster, which holds the current version.
2. **Exactly one owner.** Only the cluster that wrote a version reads it as its own. The rewrite places the target's version in the target's class and skips candidates in the source's class.
3. **Learnable by the passive cluster.** With transition history, a passive cluster must refresh to at least the active's version. `GetNamespace` and namespace replication apply the same deterministic mapping.

### Collisions and detection

A collision is a version that both clusters read as their own: `v % FVI_S == IFV_S && v % FVI_T == IFV_T`. One exists iff `IFV_S ≡ IFV_T (mod gcd(FVI_S, FVI_T))`, and then recurs every `lcm(FVI_S, FVI_T)`. Examples: increments 7/10 always admit collisions (22, 92, ...), while 10/1,000,000 with distinct IFVs never do.

Rewritten versions never collide. Versions a cluster computes natively can: forced failovers, failovers among target cells, and history at or above the target increment from before the migration. The proxy handles this two ways:

- At startup it logs a warning for each rule whose clusters admit collisions.
- For every namespace with a rule, the receiving cluster must own the forwarded namespace version exactly when it is active. Otherwise `GetNamespace` and `GetNamespaceReplicationMessages` return an error rather than forward the version. This rejects colliding versions and misconfigured rules. Because namespace replication is batched, the error stalls the whole poll until the cause is fixed; it does not drop the task.

### Operating constraints

- Planned handovers only, each started on the currently active cluster. The initiating cluster keeps its un-rewritten, lower version, so the stale side must never compute the next version.
- Rules in both directions, installed before the first handover and kept until the clusters disconnect. One rule per namespace per direction.
- Pre-flight: the namespace's current version is below the target increment, so pre-migration history cannot collide.
- No forced failovers, and no failovers or cell moves within the target, while connected, unless the startup warning is absent for the rule.
- Exactly two clusters host the namespace.

## Local validation

Build with the Go toolchain declared by go.mod:

```sh
go build -o bins/s2s-proxy ./cmd/proxy
go build -o bins/fvi-probe ./cmd/tools/fvi-probe
./scripts/generate-certs.sh
go test -tags test_dep ./... -count=1 -timeout=5m
go tool -modfile=develop/tools.mod golangci-lint run --build-tags=test_dep
```

The live probe expects S on port 7233, C on 8233, and the single proxy on 38233/37233. It uses isolated namespaces and the existing server worker's `namespace-handover` workflow. Add rewrite rules for each positive-test namespace before starting the proxy:

```sh
FVI_NAMESPACE=fvi-validation ./bins/fvi-probe
FVI_NAMESPACE=fvi-legacy ./bins/fvi-probe
FVI_NAMESPACE=fvi-control FVI_CONTROL=1 ./bins/fvi-probe
```

Use a fresh namespace for each run. The positive namespaces must have rules in both directions. The negative-control namespace must have no rewrite rules. For `fvi-legacy`, set `history.enableTransitionHistory: false` with a namespace constraint on both servers; retain `true` for the normal test. Existing namespaces already advanced beyond the fixture's initial version 8 are not reset by the probe.

The probe seeds version 8 via namespace updates, runs a signal-driven workflow with activities and timers, performs S to C handover (9 becomes 12), then C to S handover (21 becomes 29), and completes the workflow. Version 22 is skipped on the reverse path because `22 % 10 == 2` would identify C as self. Both complete histories must match event for event, including the original version-8 events.

With transition history enabled, namespace versions converge through eager refresh (9/12 becomes 12/12, then 29/21 becomes 29/29). With it disabled, the tested event-based path processes newer workflow versions while namespace metadata remains temporarily unequal. The negative control checks that Cloud rejects workflow creation with `unknown-cluster-9` when the rewrite is absent, after allowing its namespace cache to catch up.

## Omes load results

A local `throughput_stress` run used the same unequal-FVI clusters, clients pinned to S, and one Go worker on each cluster. Over 180 seconds of offered load (maximum 6 concurrent iterations and 1 new iteration/second), four handovers completed: S to C to S to C to S.

- 115 successful iterations produced 920 executions, including 690 child executions and 115 continue-as-new successors.
- All 74,958 history events and all execution statuses matched across both clusters; 21 histories crossed a version boundary.
- No unknown-cluster messages appeared in the captured server/proxy logs. Both history DLQ listings were empty after the run.
- Transient replication resync and handover retries recovered. Canceled forwarded polls also occurred during namespace-cache disagreement, which can occur in ordinary handover; no equal-FVI control was run to attribute their frequency to this prototype.

This run used OSS server revision `f93f567d8395042b132ff69685053e0282e15416` (reports 1.32.0) and Omes revision `2e00fcc313f85861172323fd0da929bb7c04f64a`. Nexus and standalone activities were disabled. The scenario covered activities, local activities, timers, signals, updates, queries, describe calls, children and continue-as-new. These short local results do not establish production readiness.

## Limits

This is a stateless prototype scoped to sequential planned handovers between two clusters. It does not cover forced failovers, durable migration-attempt/replay semantics, multi-proxy directionality, or Cloud MCN paths. The local C cluster is an OSS stand-in, not the Cloud control plane or MCN implementation.
