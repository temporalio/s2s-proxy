# Namespace export mode policy

Namespace replication sends a full metadata snapshot. A newer snapshot can
replace the receiving cluster's export mode even when the key is absent from
the snapshot. Configure the desired value for each receiver on the proxy connection.

```yaml
clusterConnections:
  - name: west-east
    # Existing local and remote cluster connection settings.
    defaultNamespaceExportModes:
      local: ACTIVE_ONLY
      remote: null
    namespaceTranslation:
      mappings:
        - local: orders.account
          remote: orders
    namespaceExportModeOverrides:
      orders.account:
        local: ACTIVE_ONLY
        remote: DISABLED
```

The connection default applies to **every namespace on that connection**. A
named override replaces both default values for that namespace. Key it by the
name on the proxy's local cluster. The proxy uses the existing namespace
translation to look up snapshots from the remote cluster.

Set both `local` and `remote` receiver values in each configured pair. A value
of `null` removes `__temporal-export-mode` from that receiver's snapshot. A
quoted `""` writes an empty string. Without a default or matching override, the
proxy passes the export mode through. In the example, the remote receiver gets
`DISABLED` for `orders` and an absent key for other namespaces on the connection.

One configured proxy rewrites responses in both directions. If both proxies
have a policy, configure the same value for each physical receiver. Swap `local`
and `remote` on the other proxy and key each override by its own local name.

Load the policy on all instances serving the configured side before attaching
namespace replication. Keep it until replication detaches and older snapshots
can no longer apply. The rewrite covers `GetNamespaceReplicationMessages` and
`GetNamespace`. Review an override before reusing its name for a different namespace.

To inspect one proxy's selected policy, include the binary metadata key
`temporal-namespace-export-modes-bin` on an admin `GetNamespace` request. For
example, pass `"1"` as the value with the Go gRPC client. When a policy applies,
the responding proxy returns a JSON pair under that same key, ordered by
receiver and sender. A `null` element means the policy removes the key. A proxy
can relay a snapshot rewritten by its peer even when its own response has no
readback header.
