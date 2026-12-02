# Namespace failover version rewrite

Temporal clusters identify which cluster owns a failover version with `version % failoverVersionIncrement == initialFailoverVersion`. When two clusters use different increments, the version the source computes for the target during a namespace handover is not one the target recognizes as its own. The target then rejects writes with `NamespaceNotActive` (for example, `unknown-cluster-9`).

The namespace failover version rewrite fixes this at the proxy. When it is enabled on a cluster connection, the proxy maps that version to the next version the target owns, in both `GetNamespaceReplicationMessages` and `GetNamespace` responses. It does not change Temporal server code or workflow history.

## Configuration

The examples in this document use two clusters:

| Cluster | Initial failover version (IFV) | Failover version increment (FVI) | Versions it owns (`v % FVI == IFV`) |
| --- | --- | --- | --- |
| S (self-hosted, local) | 1 | 7 | 1, 8, 15, 22, 29, ... |
| C (Cloud, remote) | 2 | 10 | 2, 12, 22, 32, ... |

Enable the rewrite on the cluster connection between the two clusters. Here the proxy's local cluster is S and its remote cluster is C:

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
- The proxy reads each cluster's name, initial failover version and increment from `DescribeCluster`, once per direction on first use, and caches them. It sends the `s2s-request-translation: false` header so that another proxy on the path returns raw values instead of its FVI override. If either call fails, the namespace response fails and the caller retries. The proxy also rejects the pair, failing every namespace response on the connection, if either cluster's initial failover version is not below the other cluster's increment (see [Operating constraints](#operating-constraints)).
- The proxy reads config at startup and has no dynamic config, so changing `enabled` requires a restart.

## How the rewrite works

In each direction, the source is the cluster answering the request and the target is the cluster receiving the namespace metadata. For each namespace response the proxy first decides scope, then plans the change, and only then modifies the response.

**Scope.** A namespace is in scope only when it is replicated to exactly the source and target, one of them is active, and its failover version is positive. Everything else is returned unchanged and unchecked. That includes namespaces on one side only, namespaces with a third cluster, and version 0, which local namespaces use. The proxy logs a warning for a namespace left unchanged because of a third cluster or an unexpected active cluster.

**Rewrite.** When the target is active but does not own the version, the version becomes the smallest version above it that the target owns. A candidate the source would read as its own is skipped; at most one candidate is ever skipped.

For S and C above, with the namespace starting active on S at version 8:

| Handover | Source computes, with its own FVI | Target receives |
| --- | --- | --- |
| S → C | 9, the next version after 8 that S assigns to C (`9 % 7 = 2`). C cannot own it: `9 % 10 = 9`. | 12. C owns it (`12 % 10 = 2`) and S does not (`12 % 7 = 5`). |
| C → S | 21, the next version after 12 that C assigns to S (`21 % 10 = 1`). S cannot own it: `21 % 7 = 0`. | 29. S owns it (`29 % 7 = 1`) and C does not (`29 % 10 = 9`). The first candidate, 22, is skipped because C would also own it (`22 % 10 = 2`). |

Versions the target already owns are returned unchanged, so retries and repeated reads are idempotent, and nothing is rewritten when both clusters use the same increment.

The rewrite depends only on the namespace's state, not on which message carries it or how the source computed the version. A namespace record can describe the same handover more than once: in the handover task, in later namespace tasks from the source, which keeps its own lower version, and in `GetNamespace` responses used for refresh. Each gets the same answer. It also repairs an active target holding a version from some other origin, keeping the namespace writable instead of leaving it unusable. Every rewrite is logged with the original and new version.

**Failover history.** Only the last history entry is rewritten, and only when it records the version being rewritten. Earlier entries are left as they are, so the history keeps its order and stays one-to-one. Mapping each entry on its own could reorder or merge entries.

**Batches.** Every task in a namespace replication batch is planned before any task is changed. If one task is rejected, the whole response fails unmodified.

## Why it works

Temporal takes namespace activeness from the replication config, compares versions numerically, and otherwise only asks whether a version is its own. An unknown owner is fine. The handover is correct when three properties hold:

1. **Increasing across clusters.** Each new active cluster writes above every version used before. The rewrite only raises versions, and handovers start on the active cluster, which holds the current version.
2. **Exactly one owner.** Only the cluster that wrote a version reads it as its own. Rewritten versions are in the target's class and never in the source's.
3. **Learnable by the passive cluster.** With transition history, a passive cluster refreshes the namespace and needs at least the active's version. Both response paths apply the same deterministic mapping.

## Collisions and detection

A collision is a version that both clusters read as their own: `v % FVI_S == IFV_S && v % FVI_T == IFV_T`. One exists if and only if `IFV_S ≡ IFV_T (mod gcd(FVI_S, FVI_T))`, and then recurs every `lcm(FVI_S, FVI_T)`. For example, increments 7 and 10 always admit collisions (22, 92, ...), while increments 10 and 1,000,000 with different initial versions never do.

Rewritten versions never collide. Versions a cluster computes itself can: forced failovers, failovers between target cells, and history from before the migration.

- **Warning.** When the proxy first loads the clusters' settings, it logs a warning if the two clusters admit collisions.
- **Ownership check.** For an in-scope namespace with the source active, the target must not own the version. Otherwise the proxy returns an error instead of forwarding a version the target would read as its own. Namespace replication is fetched in batches, so the error stalls replication for every namespace on the connection until it is fixed. No task is dropped.

## Operating constraints

- Use planned handovers only, each started on the currently active cluster. The cluster that starts a handover keeps its own, lower version, so the other cluster must never compute the next version from it.
- Enable the feature before the first handover, and keep it on until the clusters disconnect.
- Before the migration, check that the namespace's failover version is below the target cluster's increment, so that history from before the migration cannot collide.
- If the collision warning appears, do not run forced failovers, or failovers and cell moves within the target, while the clusters are connected.
- The namespace must be hosted on exactly two clusters. Other namespaces are left unchanged, so a handover involving a third cluster is not translated.
- Each cluster's initial failover version must be below the other cluster's increment: `max(IFV_S, IFV_T) < min(FVI_S, FVI_T)`. Otherwise every version one cluster can own may also be owned by the other, so no handover can produce a version only the new active cluster owns. For example, with source IFV 1 and FVI 10 and target IFV 11 and FVI 1,000,000, every target version (1,000,011, 2,000,011, ...) leaves remainder 1 modulo 10. The requirement also guarantees the rewrite skips at most one candidate. Temporal 1.32.0 and later already refuse to register a remote cluster that breaks it, and the S2C control plane rejects such a pair, so in practice the Cloud cell's initial failover version must be below the self-hosted increment.
- Disabling the feature while a namespace is mid-migration makes the next handover produce a version the target cannot own.
