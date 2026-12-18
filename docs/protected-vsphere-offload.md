# Release procedure for protected vSphere offload

**Leave offload paused until the release administrator has verified both the
upgrade and physical acceptance.** The operator does not install an approval.
The feature flag alone cannot authorize work. These steps cover XCOPY, vSphere
NFS array copy and CSI volume import, including CSI-only maps. CSI import uses
the same authorization checks and still runs without a worker. Only a local
destination is supported. Ordinary CDI and other providers keep their existing
paths.

## Prepare the installation

1. Complete [legacy containment](legacy-offload-containment.md) twice on every
   affected destination. Record the installation, old and new lock pools, all
   grants checked, each map and queued request UID and generation, each active
   operation's terminal disposition, completed claims and warm checkpoints.
   Preserve the holds through upgrade. Resolve every remaining credential
   exposure and outstanding array or CSI operation with its owner. Never
   resume or adopt a running legacy disk. Keep old writers stopped.
2. Install the CRDs, admission configurations, RBAC, operator, API, controllers
   and worker from one verified build. Keep the installation namespace on the
   destination reserved for administrators and trusted controllers. Deny
   tenant access to its workloads, logs, exec, ServiceAccounts, configuration
   and Secrets. Protect all approved credential locations against tenant writes,
   including deletion and recreation. Restrict writes to the release record to
   release administrators through cluster admission policy. Controllers need
   unrelated ConfigMap writes. Verify the policy with the actual identities.
3. With legacy writers gone and **no** `forklift-offload-release` ConfigMap,
   set `feature_copy_offload: "true"` in the ForkliftController. Use
   `api_image_fqin`, `controller_image_fqin`, `populator_controller_image_fqin`
   and `populator_vsphere_copy_offload_image_fqin` to override mutable tags
   with the approved full `repository@sha256:…` references. Verify the actual
   images and image IDs, including mirrors and architecture. Wait for full
   rollout and termination of all old replicas. Check that the API Service
   routes only to the matching API Pods on TCP 443 to 8443. Both
   `forklift-api-offload` webhooks must be active, fail closed and serve
   requests with a valid CA.
4. Use one new protected Lease namespace for every rescan of the same hosts.
   The default is `forklift-<installation namespace>-leases`. Override
   `controller_host_lease_namespace` if it exceeds 63 characters or collides
   with an existing namespace. Replace any persisted `openshift-mtv` value.
   Never use the installation, a target, `default`, `kube-*` or `openshift-*`.
   Never switch pools before all prior operations have drained.

From a trusted administrator workstation, set `ctx`, `install`, `populator`
and `tmp` to the reviewed context, installation namespace, populator Deployment
name and private temporary directory. The usual Deployment name is
`forklift-volume-populator-controller`. Render both files from one snapshot.
Review the namespace, worker ServiceAccount, Role and RoleBinding before use.

```sh
tool=operator/config/rbac/offload/install.py
kubectl --context "$ctx" -n "$install" get deployment "$populator" -o json > "$tmp/populator.json"
python3 "$tool" namespace < "$tmp/populator.json" > "$tmp/namespace.json"
python3 "$tool" access < "$tmp/populator.json" > "$tmp/access.json"
kubectl --context "$ctx" create -f "$tmp/namespace.json"
```

Stop on any error or collision. Verify the new namespace UID, isolation, lack
of other Leases and absence of existing grants to the worker identity. Then
run `kubectl --context "$ctx" create -f "$tmp/access.json"`. On a partial
installation, review each live object and owner before creating anything
missing. Never overwrite an existing grant by name.

## Reauthorize configurations

With submissions still held, permit only reviewed spec edits under the
original responsible users or their authorized replacements. Record each
new UID and generation in the restricted cutover record.

- The StorageMap editor needs read access to both Providers and every
  referenced array Secret in the **source Provider namespace**. Outside the
  installation namespace the editor must also be allowed to read the source
  Provider login. Use trusted HTTPS endpoints. API and SSH cloning require an
  administrator-enrolled source in the installation namespace. Use a distinct
  bound Host login for API cloning and Provider-owned keys for SSH.
- Reapprove the StorageMap first, then its Plan. For example, set
  `spec.provider.source.uid` to the current Provider UID on each. Use a real
  spec change if already set. Create a fresh Migration or reapprove eligible,
  never-started queued work with the current `spec.plan.uid`. Metadata and
  status edits cannot grant approval. Recheck the provider pair, destination,
  both maps and all execution inputs. A changed validating webhook revision,
  including a CA rotation, invalidates earlier approvals.
- The Plan author and Migration starter need reads on the referenced maps and
  Providers and VM creation rights in the target. The starter also needs a
  Plan read. Sharing a map grants use of its array credential. It does not
  grant Secret reads. Administrators may rotate or replace an approved
  Secret at its approved name. Keep control of that name throughout rotation.
  Stop or resolve work using superseded identities before retrying.
- Export of an inspection, conversion, unlock or warm CDI credential requires
  both actors to have read permission on the original and Secret creation
  permission at the consumer. Check the actual Plan and target namespaces.
  A warm importer can see the authorized Provider or Host login. Use a
  separately approved login or decline that transfer if it cannot be shared.
  Never include array credentials, SSH keys or sessions in tenant inputs.

## Verify the release

Keep two reviewed, immutable reports outside the cluster, one for cleanup
and one for acceptance. Include the release digests, destination, configuration
revisions, dates, owners and outcomes. Record identifiers only. For acceptance
use a separate, isolated certification installation with synthetic accounts,
lab-only hosts, storage and approval. Never reuse its approval in production.

| Check | Required observation |
| --- | --- |
| Upstream and downstream installation | Verify the actual CSV, operator reconciliation and effective permissions after a restart. Neither runtime controller can read or write cluster RBAC. Recheck legacy denials. Verify `forklift-populator` in the installation has only get/create/update on rescan Leases in the dedicated pool, apart from platform self-review and discovery. Require denied access to unrelated Leases, Secrets, Pods, PVCs, PVs and RBAC. |
| Authorization | Exercise a user and a tenant ServiceAccount on a shared map without array Secret access. Test edits, replacements, missing webhooks, mismatched images and unsupported remote offload. A public data source alone must never launch work. |
| Placement | Test a custom installation, distinct Plan and target projects, scheduler gates, OpenShift SCC selection with UID/GID 107, quota, image pulls, topology, network access and per-host limits. Observe all Secret writes and Pods through retries and failures. Only explicitly authorized consumer inputs may enter tenant namespaces. Check logs, events, status and metrics for synthetic credential values. |
| Storage | Verify actual disk checksums, PV and claim UIDs for immediate and delayed binding, cold block XCOPY, filesystem NFS, mixed CSI import and warm base plus a later CBT checkpoint. Exercise restart, cancellation, deletion during handoff, retained workers and worker loss. Check ordinary CDI and unaffected populators. |
| FlashSystem | Run two Plans sharing one credential and a third on another account. Check a second array, concurrent startup, refresh, password rotation, replacement, projection timeout and restart. One consumer finishing must preserve the other sessions. |

## Approve this installation

Only after both reviews pass, prepare this immutable ConfigMap outside the
repository. Substitute the exact verified values. Each revision is the live
`metadata.uid` and decimal `metadata.generation` separated by a colon. Compare
against the reviewed installation again immediately before creation. Use
lowercase SHA-256 hashes of the two reports. The hashes identify the reports.
The administrator is responsible for their contents and for confirming
effective RBAC, legacy revocation, storage and scheduler behavior.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: forklift-offload-release
  namespace: <installation>
immutable: true
data:
  enabled: "true"
  protocol: v1
  cleanupSHA256: "<cleanup report hash>"
  acceptanceSHA256: "<physical acceptance report hash>"
  validatingRevision: "<forklift-api-offload validating UID>:<generation>"
  mutatingRevision: "<forklift-api-offload mutating UID>:<generation>"
  apiDeployment: "<API Deployment name>"
  apiImage: "<approved API image with digest>"
  apiRevision: "<API Deployment UID>:<generation>"
  planDeployment: "<Plan Deployment name>"
  planServiceAccount: "<Plan Deployment ServiceAccount name>"
  planImage: "<approved Plan controller image with digest>"
  planRevision: "<Plan Deployment UID>:<generation>"
  populatorDeployment: "<populator Deployment name>"
  populatorImage: "<approved populator controller image with digest>"
  populatorRevision: "<populator Deployment UID>:<generation>"
  workerImage: "<approved VSPHERE_COPY_OFFLOAD_POPULATOR_IMAGE with digest>"
  workerUID: "<forklift-populator ServiceAccount UID>"
  leaseNamespace: "<HOST_LEASE_NAMESPACE>"
  leaseUID: "<rescan namespace UID>"
```

Create the reviewed file with
`kubectl --context "$ctx" -n "$install" create -f "$tmp/release.yaml"`.
Creation can unblock queued work. Keep legacy holds and release only
authorized submissions and protected writers. Confirm that rechecking
approval, staging and dispatch succeed for the intended UIDs. Recheck all
evidence after any drift. Never restore the old ConfigMap blindly.

## Diagnose, pause or roll back

An `OffloadNotAuthorized` Plan condition identifies blocked verification or
approval. Resolve the reported prerequisite before retrying. For a disk,
read the target PVC UID and inspect only the corresponding protected work.

```sh
uid=$(kubectl --context "$ctx" -n "$target" get pvc "$claim" -o jsonpath='{.metadata.uid}')
kubectl --context "$ctx" -n "$install" get configmap "offload-work-$uid" \
  -o custom-columns='UID:.metadata.uid,WORKER:.metadata.annotations.forklift\.konveyor\.io/offload-worker-uid,PV:.metadata.annotations.forklift\.konveyor\.io/offload-pv-uid,RESULT:.metadata.annotations.forklift\.konveyor\.io/offload-result,RECOVERY:.metadata.annotations.forklift\.konveyor\.io/offload-recovery,CLEANED:.metadata.annotations.forklift\.konveyor\.io/offload-cleaned'
```

- The final PVC and local data source stay in the target. The worker
  `populate-<UID>`, prime `prime-<UID>` and scoped disk Secret are protected.
  An administrator can inspect protected logs and share redacted findings.
  With retention enabled, terminal workers are eligible for removal after
  one hour or earlier on work deletion. Retention does not retain the disk
  Secret. FlashSystem projects only the current session file. Sessions are
  scoped by original credential UID, endpoint and account. A password change
  refreshes the file. A changed identity requires a separate session.
- For `RecoveryRequired`, worker loss, an unproven registration or conflicting
  claims, fence writes. Have the storage owner confirm the array operation,
  PV UID, actual claim UID, data and reclaim policy. Keep any held prime and
  finalizer until ownership and data disposition are settled. Only discard a
  held prime after explicit storage recovery approval. Never restart a copy
  to discover its outcome. Preserve Bound disks and CDI checkpoint history.
- To pause, freeze submissions and delete the reviewed release record with
  `kubectl --context "$ctx" -n "$install" delete configmap forklift-offload-release`.
  This blocks new checks and gate release. In-flight operations may continue.
  A sustained blocker can fail an executing Plan. Keep the matched controllers,
  admission, worker configuration and lock pool installed through cancellation,
  handoff and cleanup. Check the work result, `cleaned`, actual claims and
  array state. Reconcile unused session cleanup and confirm external session
  expiry or revocation separately.
- Only after drain, set `feature_copy_offload: "false"`. For rollback retain
  containment, including the CSI hold and legacy grant denials. Never restore
  unsafe writers, legacy permissions, the shared cache or previous approvals.
