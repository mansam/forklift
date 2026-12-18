package vsphere

import (
	"context"
	"encoding/json"
	"math/rand"
	"reflect"
	"slices"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	planbase "github.com/kubev2v/forklift/pkg/controller/plan/adapter/base"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	inventory "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
	"github.com/kubev2v/forklift/pkg/storage/resolver"
)

type diskRegistrar struct {
	*Builder
}

// Match the worker's direct copy capabilities using the trusted inventory.
func directCopyMethod(disk inventory.Disk, vendor api.StorageVendorProduct) (method string) {
	switch vendor {
	case api.StorageVendorProductVantara, api.StorageVendorProductPureFlashArray, api.StorageVendorProductPrimera3Par:
		if disk.VVolID != "" {
			return string(resolver.DiskTypeVVol)
		}
		if disk.RDM {
			return string(resolver.DiskTypeRDM)
		}
	case api.StorageVendorProductFlashSystem:
		if disk.RDM {
			return string(resolver.DiskTypeRDM)
		}
	}
	return
}

func (r *diskRegistrar) registerDisk(pvc *core.PersistentVolumeClaim, spec api.VSphereXcopyVolumePopulatorSpec, array string, disk inventory.Disk, hosts []string) (err error) {
	ctx := context.TODO()
	namespace := settings.ControllerNamespace()
	sc := &storage.StorageClass{}
	err = offload.LiveReader(r.Client).Get(ctx, client.ObjectKey{Name: *pvc.Spec.StorageClassName}, sc)
	if err != nil {
		return liberr.Wrap(err)
	}
	if sc.DeletionTimestamp != nil || sc.UID == "" || sc.Provisioner == "" {
		return liberr.New("offload requires a live storage class and provisioner")
	}
	provider, err := r.Source.Provider.SecretKey()
	if err != nil {
		return
	}
	record := work.Record{
		Version:         work.Version,
		Plan:            work.Ref(r.Plan),
		Migration:       work.Ref(r.Migration),
		StorageMap:      work.Ref(r.Map.Storage),
		Source:          work.Ref(r.Source.Provider),
		Destination:     work.Ref(r.Destination.Provider),
		Target:          client.ObjectKeyFromObject(pvc),
		Spec:            spec,
		DiskKey:         disk.Key,
		SourceHost:      pvc.Labels[api.LabelSourceHost],
		NAA:             pvc.Labels[TemplateNAALabel],
		StorageClass:    sc.Name,
		StorageClassUID: sc.UID,
		Driver:          sc.Provisioner,
		VolumeMode:      *pvc.Spec.VolumeMode,
		AccessMode:      pvc.Spec.AccessModes[0],
		Capacity:        pvc.Spec.Resources.Requests.Storage().Value(),
		ProviderSecret:  provider,
		ArraySecret:     client.ObjectKey{Namespace: r.Map.Storage.Spec.Provider.Source.Namespace, Name: array},
	}
	if importer := pvc.Annotations[planbase.AnnSecret]; importer != "" {
		record.Importer = work.Reference{Namespace: pvc.Namespace, Name: importer}
	}
	if record.VolumeMode == core.PersistentVolumeBlock {
		record.CloneMethod = directCopyMethod(disk, api.StorageVendorProduct(spec.StorageVendorProduct))
		if record.CloneMethod == "" {
			record.CloneMethod = r.esxiCloneMethod()
		} else {
			hosts = nil
		}
	}
	// The association is independent of the target name. Persist the host
	// before creating the PVC and each UID before the next create.
	association := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: record.AssociationName()}}
	err = offload.LiveReader(r.Client).Get(ctx, client.ObjectKeyFromObject(association), association)
	var previous work.Record
	switch {
	case k8serr.IsNotFound(err):
		if len(hosts) != 0 {
			record.Spec.MigrationHost = hosts[rand.Intn(len(hosts))]
		} else if record.CloneMethod == api.ESXiCloneMethodAPI {
			record.Spec.MigrationHost = record.SourceHost
		}
	case err != nil:
		return liberr.Wrap(err)
	default:
		if association.DeletionTimestamp != nil || json.Unmarshal([]byte(association.Data["disk"]), &previous) != nil {
			return liberr.New("invalid protected offload disk association")
		}
		if len(hosts) != 0 && !slices.Contains(hosts, previous.Spec.MigrationHost) {
			return liberr.New("registered migration host no longer approved")
		}
		if !previous.MatchesMigration(r.Migration) {
			return liberr.New("registered offload Migration changed")
		}
		record.Migration = previous.Migration
		record.Spec.MigrationHost = previous.Spec.MigrationHost
		record.SourceHost = previous.SourceHost
		record.NAA = previous.NAA
		record.TargetUID, record.DataSourceUID = previous.TargetUID, previous.DataSourceUID
	}
	data, err := r.buildDiskCredentials(&record)
	if err != nil {
		return
	}
	if association.ResourceVersion == "" {
		err = r.saveRegistration(association, &record)
		if err != nil {
			return
		}
	} else if previous != record {
		return liberr.New("offload disk registration does not match the approved inputs")
	}
	labels := pvc.Labels
	err = r.ensureTarget(association, &record, pvc)
	if err != nil {
		return
	}
	vp := &api.VSphereXcopyVolumePopulator{
		ObjectMeta: meta.ObjectMeta{Namespace: record.Target.Namespace, Name: record.Target.Name, Labels: labels,
			OwnerReferences: []meta.OwnerReference{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: record.Target.Name, UID: record.TargetUID}}},
		Spec: record.Spec,
	}
	err = r.ensureTarget(association, &record, vp)
	if err != nil {
		return
	}
	err = r.ValidateOffload()
	if err != nil {
		return
	}
	cm, err := r.ensureWork(association, &record)
	if err != nil {
		return
	}
	if cm.Annotations[work.AnnCancel] != "" || cm.Annotations[work.AnnResult] != "" && cm.Annotations[work.AnnResult] != work.Succeeded {
		return liberr.New("protected disk execution stopped")
	}
	if cm.Annotations[work.AnnPVUID] != "" || cm.Annotations[work.AnnCopyResult] != "" || cm.Annotations[work.AnnResult] == work.Succeeded {
		return nil
	}
	return r.ensureDiskCredential(cm, work.SecretName(record.TargetUID), data)
}

func (r *diskRegistrar) saveRegistration(cm *core.ConfigMap, record *work.Record) (err error) {
	data, err := json.Marshal(record)
	if err != nil {
		return liberr.Wrap(err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["disk"] = string(data)
	if cm.ResourceVersion == "" {
		err = r.Create(context.TODO(), cm)
	} else {
		err = r.Update(context.TODO(), cm)
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	return
}

func (r *diskRegistrar) ensureTarget(association *core.ConfigMap, record *work.Record, obj client.Object) (err error) {
	uid := &record.DataSourceUID
	pvc, claim := obj.(*core.PersistentVolumeClaim)
	if claim {
		uid = &record.TargetUID
	}
	if *uid == "" {
		err = r.Destination.Create(context.TODO(), obj)
		if k8serr.IsAlreadyExists(err) {
			return liberr.New("offload target name collision without a recorded UID", "target", record.Target)
		}
		if err != nil {
			return liberr.Wrap(err)
		}
		*uid = obj.GetUID()
		if *uid == "" {
			return liberr.New("offload target create returned no UID")
		}
		err = r.saveRegistration(association, record)
	} else {
		err = offload.LiveReader(r.Destination.Client).Get(context.TODO(), record.Target, obj)
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	if claim {
		return record.ValidatePVC(pvc)
	}
	return record.ValidateDataSource(obj.(*api.VSphereXcopyVolumePopulator))
}

func (r *diskRegistrar) ensureWork(association *core.ConfigMap, record *work.Record) (cm *core.ConfigMap, err error) {
	ctx := context.TODO()
	cm, err = record.Build(association.Namespace)
	if err != nil {
		return
	}
	uid := association.Data["workUID"]
	existing := &core.ConfigMap{}
	err = offload.LiveReader(r.Client).Get(ctx, client.ObjectKeyFromObject(cm), existing)
	switch {
	case k8serr.IsNotFound(err) && uid == "":
		if settings.Settings.RetainPopulatorPods {
			cm.Annotations = map[string]string{work.AnnRetain: "true"}
		}
		err = r.Create(ctx, cm)
		if err != nil {
			return nil, liberr.Wrap(err)
		}
	case err != nil:
		return nil, liberr.Wrap(err)
	default:
		cm = existing
	}
	got, err := work.Parse(cm)
	if err != nil || got != *record || cm.DeletionTimestamp != nil || (uid != "" && string(cm.UID) != uid) {
		return nil, liberr.New("protected offload work collision")
	}
	if uid == "" {
		association.Data["workUID"] = string(cm.UID)
		err = r.saveRegistration(association, record)
	}
	return
}

func (r *diskRegistrar) ensureDiskCredential(cm *core.ConfigMap, name string, data map[string][]byte) (err error) {
	ctx := context.TODO()
	key := client.ObjectKey{Namespace: cm.Namespace, Name: name}
	secret := &core.Secret{}
	err = offload.LiveReader(r.Client).Get(ctx, key, secret)
	switch {
	case k8serr.IsNotFound(err):
		secret.ObjectMeta = meta.ObjectMeta{Namespace: key.Namespace, Name: key.Name,
			OwnerReferences: []meta.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: cm.Name, UID: cm.UID, Controller: ptr.To(true)}}}
		secret.Data = data
		err = r.Create(ctx, secret)
	case err != nil:
		return liberr.New("failed to read protected offload credential")
	default:
		if !meta.IsControlledBy(secret, cm) || secret.DeletionTimestamp != nil {
			return liberr.New("protected offload credential collision")
		}
		if reflect.DeepEqual(secret.Data, data) {
			return
		}
		secret.Data = data
		err = r.Update(ctx, secret)
	}
	if err != nil {
		return liberr.New("failed to write protected offload credential")
	}
	return
}
