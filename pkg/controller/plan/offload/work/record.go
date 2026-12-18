// Package work defines the private vSphere copy contract between the Plan
// controller and the destination populator controller.
package work

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const (
	Version    = "v1"
	DiskPrefix = "offload-disk-"
	Prefix     = "offload-work-"
	Finalizer  = "forklift.konveyor.io/offload-cleanup"
)

// Reference identifies a specific approved object revision.
type Reference struct {
	Namespace  string
	Name       string
	UID        types.UID
	Generation int64
}

// Ref returns only the object's identity and revision.
func Ref(o meta.Object) Reference {
	return Reference{o.GetNamespace(), o.GetName(), o.GetUID(), o.GetGeneration()}
}

// Record contains only authorized references and execution parameters.
// All Secret names resolve on the management cluster, which is also the
// destination. Administrators may rotate or replace the referenced Secrets.
type Record struct {
	Version                           string
	Plan, Migration, StorageMap       Reference
	Source, Destination               Reference
	Target                            types.NamespacedName
	TargetUID, DataSourceUID          types.UID
	Importer                          Reference
	Spec                              api.VSphereXcopyVolumePopulatorSpec
	DiskKey                           int32
	SourceHost, NAA                   string
	StorageClass, Driver              string
	StorageClassUID                   types.UID
	VolumeMode                        core.PersistentVolumeMode
	AccessMode                        core.PersistentVolumeAccessMode
	Capacity                          int64
	CloneMethod                       string
	ProviderSecret, ArraySecret       types.NamespacedName
	Host                              Reference
	HostSecret, SSHPrivate, SSHPublic types.NamespacedName
}

// RequiresLease reports whether this worker performs ESXi rescans.
func (r *Record) RequiresLease() bool {
	switch r.CloneMethod {
	case api.ESXiCloneMethodAPI, api.ESXiCloneMethodSSH, api.ESXiCloneMethodVIB:
		return r.VolumeMode == core.PersistentVolumeBlock
	}
	return false
}

// CopyMethod identifies the only permitted runtime copy method.
func (r *Record) CopyMethod() string {
	if r.VolumeMode == core.PersistentVolumeFilesystem {
		return "nfs"
	}
	return r.CloneMethod
}

// Name returns the name of the immutable record for a target PVC.
func Name(uid types.UID) string { return Prefix + string(uid) }

// WorkerName identifies the only worker for a registered PVC.
func WorkerName(uid types.UID) string { return "populate-" + string(uid) }

// SecretName returns the protected disk credential name.
func SecretName(uid types.UID) string { return "offload-credentials-" + string(uid) }

// Build constructs the protected work record after both successful creates.
func (r *Record) Build(namespace string) (cm *core.ConfigMap, err error) {
	if namespace == "" || namespace == r.Target.Namespace || r.TargetUID == "" || r.DataSourceUID == "" {
		return nil, liberr.New("offload registration requires a protected namespace and created target identities")
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	cm = &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: Name(r.TargetUID), Finalizers: []string{Finalizer}},
		Immutable:  ptr.To(true),
		Data:       map[string]string{"work": string(data)},
	}
	return
}

// Parse validates the immutable identity of a protected record. Callers must
// read it from the installed namespace and check deletion before dispatch.
func Parse(cm *core.ConfigMap) (record Record, err error) {
	if cm.UID == "" || !ptr.Deref(cm.Immutable, false) || !slices.Contains(cm.Finalizers, Finalizer) ||
		json.Unmarshal([]byte(cm.Data["work"]), &record) != nil || record.Version != Version ||
		cm.Name != Name(record.TargetUID) || record.TargetUID == "" || record.DataSourceUID == "" ||
		record.Target.Namespace == "" || cm.Namespace == record.Target.Namespace || record.Target.Name == "" ||
		record.Migration.UID == "" || record.Plan.UID == "" || record.Source.UID == "" || record.Destination.UID == "" ||
		record.StorageMap.UID == "" || record.Driver == "" || record.StorageClassUID == "" || record.Capacity <= 0 ||
		record.Spec.SecretName != "" || record.Spec.VmId == "" || record.Spec.VmdkPath == "" ||
		record.ProviderSecret.Namespace != record.Source.Namespace || record.ArraySecret.Namespace != record.Source.Namespace ||
		record.ProviderSecret.Name == "" || record.ArraySecret.Name == "" {
		return Record{}, liberr.New("invalid protected offload work record")
	}
	return
}

// ValidatePVC checks the target identity and every storage input used by the
// worker. The PVC's annotations and labels are never execution inputs.
func (r *Record) ValidatePVC(pvc *core.PersistentVolumeClaim) (err error) {
	ref := pvc.Spec.DataSourceRef
	if pvc.UID == "" || pvc.UID != r.TargetUID || pvc.Name != r.Target.Name || pvc.Namespace != r.Target.Namespace || pvc.DeletionTimestamp != nil ||
		ref == nil || ref.Name != r.Target.Name || ref.Kind != api.VSphereXcopyVolumePopulatorKind ||
		ptr.Deref(ref.APIGroup, "") != api.SchemeGroupVersion.Group || ptr.Deref(ref.Namespace, "") != "" ||
		ptr.Deref(pvc.Spec.StorageClassName, "") != r.StorageClass || ptr.Deref(pvc.Spec.VolumeMode, "") != r.VolumeMode ||
		len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != r.AccessMode ||
		pvc.Spec.Resources.Requests.Storage().Value() != r.Capacity || pvc.Spec.Selector != nil || pvc.Spec.VolumeAttributesClassName != nil {
		return liberr.New("offload target identity or storage settings changed")
	}
	return
}

// ValidateDataSource checks the exact created CR, its PVC owner and its spec.
func (r *Record) ValidateDataSource(vp *api.VSphereXcopyVolumePopulator) (err error) {
	if vp.UID == "" || vp.UID != r.DataSourceUID || vp.Namespace != r.Target.Namespace || vp.Name != r.Target.Name ||
		vp.DeletionTimestamp != nil || vp.Spec != r.Spec || len(vp.OwnerReferences) != 1 {
		return liberr.New("offload data source identity or settings changed")
	}
	o := vp.OwnerReferences[0]
	if o.Kind != "PersistentVolumeClaim" || o.APIVersion != "v1" || o.Name != r.Target.Name || o.UID != r.TargetUID {
		return liberr.New("offload data source does not belong to the registered PVC")
	}
	return
}

// Protected annotations distinguish terminal worker state from a confirmed handoff.
const (
	Recovery      = "RecoveryRequired"
	AnnPVName     = "forklift.konveyor.io/offload-pv-name"
	AnnPVUID      = "forklift.konveyor.io/offload-pv-uid"
	AnnRetain     = "forklift.konveyor.io/offload-retain"
	AnnCancel     = "forklift.konveyor.io/offload-cancel"
	AnnCleaned    = "forklift.konveyor.io/offload-cleaned"
	Canceled      = "Canceled"
	AnnCopyResult = "forklift.konveyor.io/offload-copy-result"
	AnnResult     = "forklift.konveyor.io/offload-result"
	Succeeded     = "Succeeded"
	Failed        = "Failed"
)

// AnnMetrics stores sanitized, advisory worker measurements on the protected work.
const AnnMetrics = "forklift.konveyor.io/offload-metrics"

// Status derives the reported outcome exclusively from the protected record.
func Status(cm *core.ConfigMap) (status api.VSphereXcopyVolumePopulatorStatus) {
	_ = json.Unmarshal([]byte(cm.Annotations[AnnMetrics]), &status)
	status.Result = ""
	switch cm.Annotations[AnnResult] {
	case Succeeded:
		if cm.Annotations[AnnCleaned] == "true" {
			status.Result = "success"
			status.Progress = "100"
		}
	case Failed:
		status.Result = "failure"
	case Canceled, Recovery:
		status.Result = cm.Annotations[AnnResult]
	}
	return
}

// AssociationName identifies a disk independently of the target name or UID.
func (r *Record) AssociationName() string {
	if r.Importer.Namespace != "" && r.Target.Name == "" {
		hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%s", r.Migration.UID, r.Spec.VmId)))
		return fmt.Sprintf("%simporter-%x", DiskPrefix, hash[:16])
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", r.Migration.UID, r.Spec.VmId, r.DiskKey)))
	return fmt.Sprintf("%s%x", DiskPrefix, hash[:16])
}
