# Namespace export mode during S2C

Namespace replication sends a full metadata snapshot. A newer snapshot can
replace the receiving cluster's export mode even when the key is absent from
the snapshot. Configure the desired value for each receiver on the Cloud-side
proxy connection.

```yaml
clusterConnections:
  - name: migration
    # Existing local and remote cluster connection settings.
    namespaceExportModeOverrides:
      "11111111-1111-1111-1111-111111111111":
        local: ACTIVE_ONLY
        remote: null
```

Use the replicated namespace UUID. In this example the local receiver is Cloud
and the remote receiver is self-hosted. Set both values explicitly. Use `null`
when the receiver's key should be absent, or quote `""` to preserve an empty value.
Derive the Cloud value from the existing Cloud sink and use the self-hosted
value observed before Start.

Configure only the Cloud-side proxy for S2C. It rewrites responses in both
directions, so the customer proxy needs no configuration or upgrade. If both
proxies use the override, configure the same value for each receiver. Swap
`local` and `remote` on the other proxy because the labels are relative to that
proxy. Reapplying the same value has the same result.

Install the policy on all serving Cloud-side instances before replication
attaches. Keep it through handover and handback and until replication is
detached and older snapshots can no longer apply. The rewrite covers queued
namespace tasks and eager namespace responses.
