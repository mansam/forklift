# vSphere XCOPY Volume Populator: Host Lease Management

To prevent overloading ESXi hosts during concurrent migrations, the vsphere-copy-offload-populator uses a distributed lease mechanism based on Kubernetes Lease objects. This ensures that heavy operations like storage rescans are serialized per ESXi host.

### How It Works

- **Lease-based Locking**: Before performing operations that could destabilize an ESXi host (such as rescanning storage), the populator acquires a lease specific to that host.
- **Concurrent Slots**: Multiple populators can work on the same host concurrently (default: 2 slots per host).
- **Automatic Renewal**: Leases are automatically renewed while work is in progress.
- **Auto-expiration**: Leases expire automatically after the configured duration to prevent deadlocks.

### Configuration

A release administrator [installs the dedicated pool](../../../docs/protected-vsphere-offload.md#prepare-the-installation).
The operator defaults to `forklift-<installation namespace>-leases`. To use a
custom namespace, set the following ForkliftController fields before installing
the worker RBAC.

```yaml
spec:
  controller_host_lease_namespace: forklift-custom-rescans
  controller_host_lease_duration_seconds: 10
```

The populator controller passes `HOST_LEASE_NAMESPACE` and the configured
`HOST_LEASE_DURATION_SECONDS` to block workers. There are two slots per
ESXi host and the duration defaults to ten seconds. Keep a single pool
across Plans. Drain every operation before changing the namespace. Keep
other Leases and all credentials out of the pool. NFS workers have no
token. FlashSystem sessions use protected Secrets in the installation.

### Monitoring Leases

An administrator can inspect `holderIdentity`, `renewTime` and
`leaseDurationSeconds` in the actual pool.

```sh
oc get leases -n "$pool"
oc get lease esxi-lock-host-1234-slot-0 -n "$pool" -o yaml
```
