# Namespace failover version rewrite

Temporal clusters identify which cluster owns a failover version with `version % failoverVersionIncrement == initialFailoverVersion`. When two clusters use different increments, the version the source computes for the target during a namespace handover is not one the target recognizes as its own. The target then rejects writes with `NamespaceNotActive` (for example, `unknown-cluster-9`).

The namespace failover version rewrite fixes this at the proxy. For configured namespaces, it maps that version to the next version the target owns, in both `GetNamespaceReplicationMessages` and `GetNamespace` responses. It does not change Temporal server code or workflow history.

## Configuration

Example: the local cluster S has IFV 1 and FVI 7, and the remote cluster C has IFV 2 and FVI 10.

```yaml
clusterConnections:
  - name: migration
    # local, remote, ...
    failoverVersionIncrementTranslation:
      local: 10
      remote: 7
    namespaceFailoverVersionRewrite:
      enabled: true
      inbound: # metadata sent to the remote cluster (C)
        - namespace: my-namespace
          targetCluster: cluster-c
          sourceInitialFailoverVersion: 1
          sourceIncrement: 7
          targetInitialFailoverVersion: 2
          targetIncrement: 10
          minVersion: 9
      outbound: # metadata sent to the local cluster (S)
        - namespace: my-namespace
          targetCluster: cluster-s
          sourceInitialFailoverVersion: 2
          sourceIncrement: 10
          targetInitialFailoverVersion: 1
          targetIncrement: 7
          minVersion: 21
```

- `failoverVersionIncrementTranslation` lets the clusters connect despite unequal increments. Each cluster still uses its own increment for all version math.
- `enabled` is the feature flag. When it is false, the rules are validated but ignored: no rewrite, no ownership check and no warning. Config is read at startup, so changing the flag requires a proxy restart.
- A rule applies only to the namespace it names. Each direction can have one rule per namespace, and `targetCluster` names the cluster receiving the metadata in that direction.
- Namespace and cluster names are matched as returned by the upstream cluster, before namespace translation.
- Versions below `minVersion` are never rewritten. Set it to the namespace's failover version when the migration starts.

## How the rewrite works

A version is rewritten only when the target cluster is active and the version is one the source computed for the target (`v % sourceIncrement == targetInitialFailoverVersion`). It becomes the smallest version above `v` that the target owns. Candidates the source would read as its own are skipped.

| Handover | Source computes | Target receives |
| --- | --- | --- |
| S → C | 9 (`9 % 10 = 9`, unknown on C) | 12 (`12 % 10 = 2`, C) |
| C → S | 21 (`21 % 7 = 0`, unknown on S) | 29; 22 is skipped because `22 % 10 = 2` would read as C's own |

Versions the target already owns are returned unchanged, so retries and repeated reads are idempotent. Failover history entries are mapped the same way.

## Why it works

Temporal takes namespace activeness from the replication config, compares versions numerically, and otherwise only asks whether a version is its own. An unknown owner is fine. The handover is correct when three properties hold:

1. **Increasing across clusters.** Each new active cluster writes above every version used before. The rewrite only raises versions, and handovers start on the active cluster, which holds the current version.
2. **Exactly one owner.** Only the cluster that wrote a version reads it as its own. Rewritten versions are in the target's class and never in the source's.
3. **Learnable by the passive cluster.** With transition history, a passive cluster refreshes the namespace and needs at least the active's version. Both response paths apply the same deterministic mapping.

## Collisions and detection

A collision is a version that both clusters read as their own: `v % FVI_S == IFV_S && v % FVI_T == IFV_T`. One exists if and only if `IFV_S ≡ IFV_T (mod gcd(FVI_S, FVI_T))`, and then recurs every `lcm(FVI_S, FVI_T)`. For example, increments 7 and 10 always admit collisions (22, 92, ...), while increments 10 and 1,000,000 with different initial versions never do.

Rewritten versions never collide. Versions a cluster computes itself can: forced failovers, failovers between target cells, and history from before the migration.

- **Startup warning.** The proxy logs a warning for each rule whose clusters admit collisions.
- **Ownership check.** For every namespace with a rule, the receiving cluster must own the forwarded namespace version exactly when it is the active cluster. Otherwise the proxy returns an error instead of forwarding the version. This catches both colliding versions and missing or wrong rules. Namespace replication is fetched in batches, so the error stalls replication for every namespace on the connection until it is fixed. No task is dropped.

## Operating constraints

- Use planned handovers only, each started on the currently active cluster. The cluster that starts a handover keeps its own, lower version, so the other cluster must never compute the next version from it.
- Configure rules in both directions before the first handover, and keep them until the clusters disconnect.
- Before the migration, check that the namespace's failover version is below the target cluster's increment, so that history from before the migration cannot collide.
- If the startup warning appears for a rule, do not run forced failovers, or failovers and cell moves within the target, while the clusters are connected.
- The namespace must be hosted on exactly two clusters.
- Disabling the flag or removing a rule while a namespace is mid-migration makes the next handover produce a version the target cannot own.
