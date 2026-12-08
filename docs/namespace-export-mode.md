# Preserve namespace export mode

Namespace replication can replace the receiving cluster's namespace metadata
with a snapshot from another cluster. Enable preservation on a cluster
connection to keep each receiver's own `__temporal-export-mode` value for all
namespaces replicated between the connected clusters.

```yaml
clusterConnections:
  - name: replication
    # Existing local and remote cluster settings.
    preserveNamespaceExportMode: true
```

One proxy on the bidirectional replication path is sufficient. If both proxies
enable preservation, they read the same receiver and produce the same result
while its export setting stays stable.

For queued namespace snapshots and eager `GetNamespace` responses that list
both clusters, the proxy reads the receiving namespace by ID with
`DescribeNamespace`. An absent key stays absent. A new replica starts without
the key. A failed receiver read returns a retryable error. The connection must
allow the proxy to call `DescribeCluster` and `DescribeNamespace`.

Set export on each cluster through its usual configuration. Serialize export
mode changes with namespace replication when exact preservation is required.
The proxy reads the receiver before the receiver applies the snapshot, so a
local change made between those operations can race with replication.
