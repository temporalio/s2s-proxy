# Preserve receiver-owned namespace fields

When Temporal applies a newer namespace snapshot, it can replace the receiving
cluster's description and data. Use `preserveNamespaceFields` to carry the
receiver's current values for selected fields in the incoming snapshot.

```yaml
clusterConnections:
  - name: west-east
    # Existing local and remote cluster connection settings.
    preserveNamespaceFields:
      local:
        - info.description
        - info.data.team.owner
      remote:
        - info.data.team.owner
```

The `local` list applies to snapshots received by the local cluster. The
`remote` list applies to snapshots received by the remote cluster. An empty
list adds zero destination reads. One configured proxy can apply both lists
when both read routes are authorized. If both proxies configure the policy,
swap the lists on the peer so each physical receiver has the same selectors.
Each list applies connection-wide.

Use `info.description` or `info.data.<key>`. A data key is literal and
case-sensitive, so `info.data.team.owner` selects the single key `team.owner`.
Empty and whitespace-only keys and the characters `*`, `?`, `[` and `]`
are unsupported.
An absent key on the receiver is removed from the snapshot. An explicit empty
string stays present. For a namespace the receiver reports absent, the initial
snapshot omits the selected keys and uses an empty description when selected.
This requires a Temporal `NamespaceNotFound` detail matching the lookup UUID.

Enable the policy on trusted replication listeners that already permit
UUID-based `WorkflowService.DescribeNamespace` on the receiver. The reverse
lookup uses the connection's existing transport or proxy identity and reads
the receiver without active-cluster redirection. The replication request
continues to use the connection's credential policy. A name-scoped ACL can deny
UUID-based lookups. The configuring connection rejects a `remote` list with a
nonempty `aclPolicy.allowedNamespaces`. Before enabling a list, verify that
its route can describe the receiver by UUID using the expected route identity.

The rewrite applies to queued `GetNamespaceReplicationMessages` and global
namespace snapshots from admin `GetNamespace`. To inspect stored values, call
`DescribeNamespace` directly on the cluster. Each configured proxy reads each
distinct UUID once per queued response. The reads share a three-second budget
within the incoming deadline and run up to eight at a time. If a lookup fails,
the fetch fails before applying any rewrite, and the worker can retry its poll.
A local edit between the lookup and task application can race with that task.
