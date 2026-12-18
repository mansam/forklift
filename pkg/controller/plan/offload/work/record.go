// Package work defines the private vSphere copy contract between the Plan
// controller and the destination populator controller.
package work

import (
	"encoding/json"
	"slices"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const (
	Version   = "v1"
	Prefix    = "offload-work-"
	Finalizer = "forklift.konveyor.io/offload-cleanup"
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

// Name returns the name of the immutable record for a target PVC.
func Name(uid types.UID) string { return Prefix + string(uid) }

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
