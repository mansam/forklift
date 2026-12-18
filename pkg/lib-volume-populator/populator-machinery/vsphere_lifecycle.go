package populator_machinery

import (
	"context"
	"encoding/json"
	"slices"

	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// Keep disk results and registration identities until the migration finishes.
// One canceled or failed VM must not retire another disk's registration.
func (r *VSphereController) ownerState(ctx context.Context, record *work.Record) (stop, retire bool, err error) {
	plan := &api.Plan{}
	err = r.Sources.Get(ctx, types.NamespacedName{Namespace: record.Plan.Namespace, Name: record.Plan.Name}, plan)
	if k8serr.IsNotFound(err) {
		return true, true, nil
	}
	if err != nil {
		return false, false, liberr.Wrap(err)
	}
	if plan.UID != record.Plan.UID || plan.DeletionTimestamp != nil || plan.Spec.Archived {
		return true, true, nil
	}
	migration := &api.Migration{}
	err = r.Sources.Get(ctx, types.NamespacedName{Namespace: record.Migration.Namespace, Name: record.Migration.Name}, migration)
	if k8serr.IsNotFound(err) {
		return true, true, nil
	}
	if err != nil {
		return false, false, liberr.Wrap(err)
	}
	if migration.UID != record.Migration.UID || migration.DeletionTimestamp != nil || migration.Status.MarkedCompleted() {
		return true, true, nil
	}
	status := &plan.Status.Migration
	if migration.Spec.Canceled(ref.Ref{ID: record.Spec.VmId}) {
		stop = true
	}
	if status.ActiveSnapshot().Migration.UID == record.Migration.UID {
		if status.MarkedCompleted() {
			return true, true, nil
		}
		for _, vm := range status.VMs {
			if vm.ID == record.Spec.VmId && vm.HasAnyCondition(api.ConditionCanceled, api.ConditionFailed) {
				return true, false, nil
			}
		}
	}
	return
}

func (r *VSphereController) retireWork(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	if cm.DeletionTimestamp != nil {
		base := cm.DeepCopy()
		cm.Finalizers = slices.DeleteFunc(cm.Finalizers, func(f string) bool { return f == work.Finalizer })
		patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
		data, patchErr := patch.Data(cm)
		if patchErr != nil {
			return liberr.Wrap(patchErr)
		}
		_, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Patch(ctx, cm.Name, patch.Type(), data, meta.PatchOptions{})
		return liberr.Wrap(err)
	}
	_, retire, err := r.ownerState(ctx, record)
	if err != nil || !retire {
		return
	}
	err = r.Client.CoreV1().ConfigMaps(r.Namespace).Delete(ctx, cm.Name, buildDeleteOptions(cm))
	if err != nil && !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}
	return nil
}

// An interrupted registration may not yet have a target or a work object.
func (r *VSphereController) retireAssociation(ctx context.Context, cm *core.ConfigMap) (err error) {
	var record work.Record
	if cm.UID == "" || json.Unmarshal([]byte(cm.Data["disk"]), &record) != nil || record.Version != work.Version ||
		record.Plan.UID == "" || record.Migration.UID == "" || cm.Name != record.AssociationName() {
		return liberr.New("invalid protected disk registration")
	}
	_, retire, err := r.ownerState(ctx, &record)
	if err != nil || !retire {
		return
	}
	maps := r.Client.CoreV1().ConfigMaps(r.Namespace)
	if record.TargetUID != "" {
		_, err = maps.Get(ctx, work.Name(record.TargetUID), meta.GetOptions{})
		if err == nil {
			return nil
		}
		if !k8serr.IsNotFound(err) {
			return liberr.Wrap(err)
		}
	}
	err = maps.Delete(ctx, cm.Name, buildDeleteOptions(cm))
	if err != nil && !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}
	return nil
}
