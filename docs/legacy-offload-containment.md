# Contain legacy vSphere copy offload

Use this procedure on the affected release **before upgrade**. The release
administrator runs it with each management and destination administrator,
including for remote and former destinations. Keep vSphere XCOPY, vSphere NFS
array copy and CSI volume import paused through cutover or rollback.

The legacy Plan controller stages a full Provider Secret before making per-disk
Secrets. Its CSI import path can run **even when copy offload is disabled** and
does not create a worker. The populator controller can start work from an old
PVC and data source. Disabling the feature alone leaves queued work, grants
and previously disclosed credentials to address.

Use a trusted admin workstation with Python 3.8+ and kubectl. The helper
requires read access for each check, patch on two specific bindings for
revocation and create on SubjectAccessReviews for verification. Do not grant
these to a runtime controller. Confirm context, server and cluster identity
against the installation register before each step. Use explicit contexts,
disable shell tracing and avoid verbose client logging. Record only object
identifiers, decisions and timestamps. Never export Secret contents, Pod
environments, full audit bodies or raw credentials into a report.

## 1. Freeze submissions and retries

1. Pause submitters, schedules, automation and certification jobs. Prevent
   GitOps, operator changes and rollbacks from undoing the hold. List every
   installation, destination Provider and historical destination from the
   installation register, audit metadata and migration history. Include
   clusters with no current Plans, deleted projects or offload already off.
   Identify the actual Plan and populator writer identities from workloads and
   audit metadata, including remote Provider identities.
2. Put temporary **enforced** holds in place with the cluster administrator's
   admission controls. Verify denials with server-side dry runs or audit
   decisions for each writer before relying on a hold. A UI pause cannot stop
   reconciliation. Allow status, monitored handoff and cleanup of existing
   operations. Keep the following holds until the corresponding check passes.

| Where | Deny during the drain |
| --- | --- |
| Management | New or changed offload StorageMaps, Plans and Migration starts, resumes, retries and reference changes, including mixed disks. Permit reviewed cancellation. If cross-reference checks are unavailable, hold all submissions and permit only administrator-reviewed ordinary CDI jobs on fixed maps. |
| Every destination | Secret creation and updates by legacy Plan writers, legacy RBAC and ServiceAccount creation or changes, new PVCs by these writers, and new workers and primes from the populator controllers. Temporarily hold unrelated starts sharing those identities if needed. Deny new vSphere data sources and execution field changes by **any** identity. Prevent further shared cache writes by target workers. Keep unrelated operator leader-election Leases available. |
| Storage | Have storage owners hold unstarted import requests already submitted to CSI and pending worker Pods, including delayed binding. Account for each at the provisioner or array. A hold on new API writes cannot stop a previously accepted operation. |

If safe isolation is unavailable, use an administrator-controlled maintenance
window. Keep starts blocked, contain access to exposed projects and escalate
uncertain operations to the storage owner. Do not let a worker retry to find
out whether an array copy finished.

Use these examples from the repository root with the reviewed context names,
installation namespace and ForkliftController name in shell variables.

```sh
tool=hack/legacy-offload/containment.py
kubectl --context "$mgmt" get forkliftcontrollers.forklift.konveyor.io -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,ENABLED:.spec.feature_copy_offload,LOCKS:.spec.controller_host_lease_namespace'
kubectl --context "$mgmt" get providers.forklift.konveyor.io -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,TYPE:.spec.type'
python3 "$tool" queue --context "$mgmt"
```

`queue` joins live StorageMaps, Plans and Migrations across namespaces, including
mixed maps. A nonzero result needs investigation. Check the Migration UID,
Plan history and VM phases for every queued, running, failed, paused or retried
job. Resolve changed or missing references against historical records. Live
maps alone cannot account for past destinations or work already sent to a
driver.

## 2. Drain, then stop legacy writers

Match destination PVC UIDs to data sources and to `populate-<PVC UID>` Pods
and `prime-<PVC UID>` claims. Include failed runs, retained Pods and orphaned
objects. CSI imports carry `forklift.konveyor.io/copy-method=csi-import`.
Inspect ongoing copies and checkpoint identifiers with the storage owner.

```sh
kubectl --context "$dest" get vspherexcopyvolumepopulators.forklift.konveyor.io -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,SECRET:.spec.secretName,OWNER:.metadata.ownerReferences[*].uid'
kubectl --context "$dest" get pvc -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,PV:.spec.volumeName,PHASE:.status.phase,SOURCE:.spec.dataSourceRef.name,METHOD:.metadata.annotations.forklift\.konveyor\.io/copy-method,IMPORT:.metadata.annotations.cdi\.kubevirt\.io/storage\.import\.secretName'
kubectl --context "$dest" get pods -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,SA:.spec.serviceAccountName,PHASE:.status.phase'
kubectl --context "$dest" get datavolumes.cdi.kubevirt.io -A \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,UID:.metadata.uid,PHASE:.status.phase,SECRET:.spec.source.vddk.secretRef,CHECKPOINTS:.spec.checkpoints[*].current'
```

- Let only confirmed safe in-flight copies finish under observation, without
  issuing new credentials or starting new disks. Check actual storage completion,
  the PV claim UID and the Bound target. Preserve completed PVCs, DataVolumes,
  current and previous checkpoints and imported data.
- Cancel other work, including pending VMs, through the supported migration
  cancellation flow (`Migration.spec.cancel` with the affected VM IDs).
  Coordinate storage cleanup and confirm terminal operations, detachment and
  release of temporary resources. Never force-delete workers, claims, PVs,
  Leases or finalizers. If a handoff is uncertain, preserve the objects, fence
  new operations and get storage recovery assistance.
- Recheck `queue` and destination inventory. Resolve every outstanding entry
  before restarting any writer. Keep a single host-rescan lock pool through
  the drain. Do not switch Lease namespaces with copies in flight.

After drain, persist the disabled setting in the installation's source of
truth. For an operator-managed installation the equivalent API change is

```sh
kubectl --context "$mgmt" -n "$install" patch forkliftcontroller.forklift.konveyor.io "$controller" \
  --type=merge -p '{"spec":{"feature_copy_offload":"false"}}'
python3 "$tool" writers --context "$mgmt" --install "$install"
```

Repeat on each installation, including destination installations. Wait for
the Plan and populator Deployment rollouts and termination of old replicas.
`writers` checks the ForkliftController, Deployment templates and nonterminal
Pods in the named namespace. Verify custom deployments and injected settings
separately. Remove `FEATURE_COPY_OFFLOAD` and
`VSPHERE_COPY_OFFLOAD_POPULATOR_IMAGE` entirely. Even an empty image variable
registers the legacy populator. Hold unmanaged writers offline.

Keep the offload submission, data-source and legacy grant holds. In particular,
deny legacy writer creates or updates of either binding in the table below. Keep CSI
import PVC creation blocked and deny reference changes to active maps or
Plans. Only relax temporary broad writer holds for verified ordinary work
once retries have been ruled out.

## 3. Review and revoke on every destination

Use a fresh preview on each destination. First omit target arguments for
discovery. Unexpected subjects cause a nonzero exit and a review report.
Compare the complete list with historical target namespaces and administrator
ownership records, including deleted namespaces and the standalone laboratory
namespace if used.

```sh
python3 "$tool" preview --context "$dest"
```

| Binding | Expected roleRef in `rbac.authorization.k8s.io` | Exact legacy rules |
| --- | --- | --- |
| ClusterRoleBinding `populator-pv-reader-binding` | ClusterRole `populator-pv-reader` | Core persistentvolumes get |
| RoleBinding `openshift-mtv/populator-lease-reader-binding` | Role `populator-lease-reader` | coordination.k8s.io leases get/list/watch/create/update, core secrets get/update/patch limited to `storage-array-secret` |

Each subject must be the `populator` ServiceAccount of a confirmed target.
The management namespace and custom Lease setting do **not** change the
hardcoded `openshift-mtv` binding. Inspect custom Lease namespaces too.

If the role, subjects, usage or ownership are ambiguous, stop automated
revocation. Bring the complete report to the cluster administrator. For mixed
bindings, have the administrator conditionally remove only confirmed legacy
subjects while preserving unrelated access. Use the reviewed UID, resource
version and original subjects as patch tests. Check alternate bindings and
group grants. Record a separate manual verification for legitimately shared
bindings that still have subjects. An unresolved review blocks clearance.

For two confirmed historical targets named `east` and `west` the commands
are below. Replace them with the complete reviewed list. Copy the digest into
`approval` **after** inspecting the preview. Keep the admission hold in force.

```sh
python3 "$tool" preview --context "$dest" --target east --target west
python3 "$tool" revoke --context "$dest" --target east --target west --approve "$approval"
python3 "$tool" verify --context "$dest" --target east --target west --lease-namespace "$locks"
```

Revocation tests each binding's UID, resource version and subjects and clears
only the listed grants. The two patches are independent. On error, inspect
both again before retrying. Absent or empty bindings require no write.
`verify` checks both bindings and submits SubjectAccessReviews for every old SA
name, including its authenticated and ServiceAccount groups, even if the SA
has been deleted. Repeat `--lease-namespace` for each custom namespace or omit
it for the default alone. Check any additional name-restricted PV or Lease
grants separately against the actual names. Review other bindings to these
roles, any previous `populator-binding` ClusterRoleBinding to ClusterRole
`populator` from certification, and local grants. Resolve every allowed or
uncertain result before signing off.

## 4. Retire unused artifacts and track exposure

Search each historical target, installation and Lease namespace, including
`openshift-mtv`. Reconcile with audit metadata for objects already gone. Use
metadata and references only. For example, in one reviewed namespace

```sh
kubectl --context "$dest" -n "$ns" get roles.rbac.authorization.k8s.io,rolebindings.rbac.authorization.k8s.io,serviceaccounts \
  -o custom-columns='KIND:.kind,NAME:.metadata.name,UID:.metadata.uid,ROLE:.roleRef.name,SUBJECTS:.subjects[*].name'
kubectl --context "$dest" -n "$ns" get secrets \
  -o custom-columns='NAME:.metadata.name,UID:.metadata.uid,RV:.metadata.resourceVersion,OWNER:.metadata.ownerReferences[*].uid,PLAN:.metadata.labels.plan,MIGRATION:.metadata.labels.migration,POP:.metadata.labels.isPopulator,DV:.metadata.labels.isDV'
```

| Candidate | What to confirm |
| --- | --- |
| Local `populator-pvc-reader-binding`, Role `populator-pvc-reader`, SA `populator` | Exact local SA subject, local Role reference, core PVC get/list/watch and coordination Lease get/list/watch/create/update/patch. Check other bindings, custom workloads and token usage. |
| Full Provider staging Secret | Usually `<plan>-<VM ID>-<suffix>` with `isPopulator=true`. Check creation and update history even for early failures with no PVC owner, retries and CSI-only Plans. |
| Merged disk Secret | Usually `<staging name>-<disk index>`, referenced by the data source or owned by its PVC. Includes Provider and vendor credentials and potentially Host credentials or SSH keys. Check failed, overwritten and retained objects. |
| Shared `storage-array-secret` | Check the default and all historical `HOST_LEASE_NAMESPACE` values. Treat every session that may have used this cache as exposed. |
| Import, conversion and user-owned inputs | Cross-check PVC import annotations, DataVolume Secret references, active and paused consumers, all Pod volume and environment references, and application ownership. A merged Secret may still be a warm CDI input. |

Names, labels and owner references are leads only. Require independent
confirmation of creation, ownership and disuse. Have the administrator retire
confirmed unused bindings first, then unreferenced Roles and ServiceAccounts,
and retire each unused staging, disk or cache Secret individually. Use API
delete preconditions for the recorded UID **and** resource version. Recheck
references immediately before each action and stop on any change. Preserve
unrelated resources and completed disks. For active CDI inputs arrange an
authorized replacement with the owners, verify the importer and checkpoint
chain, then retire the old copy. Never bulk-delete by label or prefix.

Track **cluster cleanup** and **credential remediation** independently. Open
one restricted incident entry per credential or session family, including
former revisions, copies, overwritten entries and failed runs. Start owner
notification immediately. Coordinate rotation or revocation of Provider,
ESXi Host, array and SSH credentials, including removal of old key
authorizations. Have array owners invalidate exposed sessions at the array.
Deleting the cache cannot revoke a token. Track any other credentials exposed
in staging, conversion or diagnostic artifacts. Keep entries open until the
owner confirms completion and replacement consumers work.

| Cluster and object UID | Exposure window | Owner | Cleanup status and UTC | Rotation or revocation confirmation | Session invalidation confirmation | Evidence ID and outstanding action |
| --- | --- | --- | --- | --- | --- | --- |
| Record identifiers only | First to last possible use | Responsible team | Pending | Pending | Pending or confirmed inapplicable | Incident or change ID |

## 5. Verify twice and keep offload paused

1. Repeat `queue`, `writers`, destination inventory, `preview` and `verify` after
   operator reconciliation and a controller restart. Review successful API
   writes by writer identity since the freeze, including short-lived objects.
   Require zero new offload credential writes, grants, workers, direct sources
   and CSI import requests. A repeated reviewed `revoke` must perform no patches.
2. With the holds in place, smoke-test a separately authorized ordinary CDI
   migration with no offload plugin. Confirm importer success, Bound claim UID
   and disk contents. Compare preserved disk UIDs and checkpoint chains with
   the pre-drain record. Recheck the holds and denied access.
3. Record the result per destination, unresolved owners and evidence IDs.
   Keep the freeze through verification of the matched protected release and
   reauthorization of old configurations. A rollback also keeps it in place.

### Offline rehearsal evidence

Run `python3 -B -m unittest discover -s hack/legacy-offload -v`. The synthetic
kubectl fixture requires no cluster or credentials.

| Check | Synthetic result |
| --- | --- |
| Active XCOPY, queued NFS and CSI, including retry | Queue check blocked until terminal. An unrelated CDI request remained eligible. |
| Disabled flag with stale Deployment or old Pod, subsequent reactivation | Writer check failed until both rolled out and failed again on reactivation. |
| Two accumulated targets, both legacy bindings | First pass cleared two subject lists. Second pass performed zero patches. |
| Effective access, custom lock namespace, removed SAs | Denied fixture reviews passed. Alternate PV, Lease and cache access blocked verification. |
| Ambiguous ownership, changed roles, stale preview or concurrent replacement | No unreviewed patch succeeded. Absent grants required no writes. |

This evidence covers the admin checks against simulated responses. Real
admission denials, reconciliation, effective cluster RBAC, storage cleanup,
CDI transfer, disk integrity and external revocation remain release checks.
