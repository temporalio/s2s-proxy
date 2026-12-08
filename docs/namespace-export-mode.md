# Namespace export mode overrides

Namespace replication sends a full metadata snapshot. A newer snapshot can
replace the receiving cluster's export mode even when the key is absent from
the snapshot. Configure the desired value for each receiver on the proxy connection.

```yaml
clusterConnections:
  - name: migration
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

The connection default applies to every namespace on that connection.
A named override replaces both default values for that namespace. Use
the namespace name on the proxy's local cluster. When names differ, the proxy
uses the existing namespace translation to match responses from the remote
cluster. Set both receiver values explicitly. Use `null` when the receiver's
key should be absent, or quote `""` to preserve an empty value. With the
configuration above, `orders.account` gets `DISABLED` on the remote receiver
and the remote receiver's key is removed for other namespaces.

One proxy rewrites responses in both directions. If both proxies use the
override, configure the same value for each receiver. Swap `local` and `remote`
on the other proxy and key the override by that proxy's local name.

Load the override on all serving instances before attaching namespace
replication. Keep it until replication detaches and older snapshots can no
longer apply. The rewrite covers queued namespace tasks and eager namespace
responses. Review the override before reusing its name for a different namespace.

To check the effective settings on a serving instance, send the binary metadata key
`temporal-namespace-export-modes-bin` with a nonempty value on an admin
`GetNamespace` request. When an override applies, the response header with
the same key contains a JSON pair in receiver, sender order. A `null` element
means the override removes the key. Check each instance before using the route.
