# Namespace failover version rewrite

Temporal clusters identify which cluster owns a failover version with `version % failoverVersionIncrement == initialFailoverVersion`. When two clusters use different increments, the version the source computes for the target during a namespace handover is not one the target recognizes as its own. The target then rejects writes with `NamespaceNotActive` (for example, `unknown-cluster-9`).

The namespace failover version rewrite fixes this at the proxy. For configured namespaces, it maps that version to the next version the target owns, in both `GetNamespaceReplicationMessages` and `GetNamespace` responses. It does not change Temporal server code or workflow history.

## Configuration

Enable it on the cluster connection between the two clusters:

```yaml
clusterConnections:
  - name: migration
    # local, remote, ...
    failoverVersionIncrementTranslation:
      local: 10
      remote: 7
    namespaceFailoverVersionRewrite:
      enabled: true
```

- `failoverVersionIncrementTranslation` lets the clusters connect despite unequal increments. Each cluster still uses its own increment for all version math.
- `enabled` is the only setting, and it is off by default. When it is on, the feature covers every namespace on the connection, in both directions.
- The proxy reads each cluster's name, initial failover version and increment from `DescribeCluster`, once per direction on first use, and caches them. It sends the `s2s-request-translation: false` header so that another proxy on the path returns raw values instead of its FVI override. If either call fails, the namespace response fails and the caller retries.
- The proxy reads config at startup and has no dynamic config, so changing `enabled` requires a restart.

## How the rewrite works

In each direction, the source is the cluster answering the request and the target is the cluster receiving the namespace metadata. A version is rewritten only when the source computed it for the target (`v % sourceIncrement == targetInitialFailoverVersion`) and the target does not already own it. It becomes the smallest version above `v` that the target owns. Candidates the source would read as its own are skipped.

| Handover | Source computes | Target receives |
| --- | --- | --- |
| S → C | 9 (`9 % 10 = 9`, unknown on C) | 12 (`12 % 10 = 2`, C) |
| C → S | 21 (`21 % 7 = 0`, unknown on S) | 29; 22 is skipped because `22 % 10 = 2` would read as C's own |

All other versions are returned unchanged, so namespaces that don't need the rewrite are unaffected, and retries and repeated reads are idempotent. Failover history entries are mapped the same way, including after the source becomes active again. When both clusters use the same increment, nothing is ever rewritten.

## Why it works

Temporal takes namespace activeness from the replication config, compares versions numerically, and otherwise only asks whether a version is its own. An unknown owner is fine. The handover is correct when three properties hold:

1. **Increasing across clusters.** Each new active cluster writes above every version used before. The rewrite only raises versions, and handovers start on the active cluster, which holds the current version.
2. **Exactly one owner.** Only the cluster that wrote a version reads it as its own. Rewritten versions are in the target's class and never in the source's.
3. **Learnable by the passive cluster.** With transition history, a passive cluster refreshes the namespace and needs at least the active's version. Both response paths apply the same deterministic mapping.

## Collisions and detection

A collision is a version that both clusters read as their own: `v % FVI_S == IFV_S && v % FVI_T == IFV_T`. One exists if and only if `IFV_S ≡ IFV_T (mod gcd(FVI_S, FVI_T))`, and then recurs every `lcm(FVI_S, FVI_T)`. For example, increments 7 and 10 always admit collisions (22, 92, ...), while increments 10 and 1,000,000 with different initial versions never do.

Rewritten versions never collide. Versions a cluster computes itself can: forced failovers, failovers between target cells, and history from before the migration.

- **Warning.** When the proxy first loads the clusters' settings, it logs a warning if the two clusters admit collisions.
- **Ownership check.** For every namespace replicated to the receiving cluster, that cluster must own the forwarded namespace version exactly when it is the active cluster. Otherwise the proxy returns an error instead of forwarding the version. This catches colliding versions and versions the active cluster cannot own. Namespaces not replicated to the receiving cluster are ignored by it, so they are not checked. Namespace replication is fetched in batches, so the error stalls replication for every namespace on the connection until it is fixed. No task is dropped.

## Operating constraints

- Use planned handovers only, each started on the currently active cluster. The cluster that starts a handover keeps its own, lower version, so the other cluster must never compute the next version from it.
- Enable the feature before the first handover, and keep it on until the clusters disconnect.
- Before the migration, check that the namespace's failover version is below the target cluster's increment, so that history from before the migration cannot collide.
- If the collision warning appears, do not run forced failovers, or failovers and cell moves within the target, while the clusters are connected.
- The namespace must be hosted on exactly two clusters.
- Disabling the feature while a namespace is mid-migration makes the next handover produce a version the target cannot own.
