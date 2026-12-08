# Namespace export mode overrides

Namespace replication sends a full metadata snapshot. A newer snapshot can
replace the receiving cluster's export mode even when the key is absent from
the snapshot. Configure the desired value for each receiver on the proxy connection.

```yaml
clusterConnections:
  - name: migration
    # Existing local and remote cluster connection settings.
    namespaceExportModeOverrides:
      "11111111-1111-1111-1111-111111111111":
        local: ACTIVE_ONLY
        remote: null
```

Use the replicated namespace UUID. Set both receiver values explicitly. Use `null`
when the receiver's key should be absent, or quote `""` to preserve an empty value.

One proxy rewrites responses in both directions. If both proxies use the
override, configure the same value for each receiver. Swap `local` and `remote`
on the other proxy because the labels are relative to that proxy.

Load the override on all serving instances before attaching namespace
replication. Keep it until replication detaches and older snapshots can no
longer apply. The rewrite covers queued namespace tasks and eager namespace
responses.

To check a serving instance, send the binary metadata key
`temporal-namespace-export-modes-bin` with a nonempty value on an admin
`GetNamespace` request. When an override applies, the response header with
the same key contains a JSON pair in receiver, sender order. A `null` element
means the override removes the key. Check each instance before using the route.
