package populator_machinery

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

func (r *VSphereController) saveState(ctx context.Context, cm *core.ConfigMap) (err error) {
	_, err = r.Client.CoreV1().ConfigMaps(r.Namespace).Update(ctx, cm, meta.UpdateOptions{})
	if err != nil {
		err = liberr.Wrap(err)
	}
	return
}

func (r *VSphereController) recoverDisk(ctx context.Context, cm *core.ConfigMap, reason string) (err error) {
	cm.Annotations[annRecovery] = reason
	cm.Annotations[work.AnnResult] = work.Recovery
	err = r.saveState(ctx, cm)
	if err != nil {
		return
	}
	return liberr.New("offload disk recovery required", "reason", reason)
}

var errPrimeChanged = errors.New("offload prime identity changed")

func (r *VSphereController) getPrime(ctx context.Context, cm *core.ConfigMap, record *work.Record) (prime *core.PersistentVolumeClaim, err error) {
	prime, err = r.Client.CoreV1().PersistentVolumeClaims(r.Namespace).Get(ctx, "prime-"+string(record.TargetUID), meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	if uid := cm.Annotations[annPrimeUID]; !meta.IsControlledBy(prime, cm) || prime.UID == "" || uid != "" && (uid != string(prime.UID) || prime.Spec.VolumeName != cm.Annotations[annPVName]) {
		return nil, errPrimeChanged
	}
	return
}

func matchesClaim(ref *core.ObjectReference, namespace, name string, uid types.UID) bool {
	return ref != nil && uid != "" && ref.UID == uid && ref.Name == name && ref.Namespace == namespace
}

func (r *VSphereController) handoff(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	err = r.deleteCredential(ctx, cm, record)
	if err != nil {
		return
	}
	_, _, err = r.stopWorker(ctx, cm, record)
	if err != nil {
		return
	}
	prime, err := r.getPrime(ctx, cm, record)
	if errors.Is(err, errPrimeChanged) {
		return r.recoverDisk(ctx, cm, "PrimeChanged")
	}
	if err != nil {
		return
	}
	volumes := r.Client.CoreV1().PersistentVolumes()
	pv, err := volumes.Get(ctx, cm.Annotations[annPVName], meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return r.recoverDisk(ctx, cm, "VolumeChanged")
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	if string(pv.UID) != cm.Annotations[annPVUID] || pv.DeletionTimestamp != nil || pv.Status.Phase != core.VolumeBound || pv.ResourceVersion == "" || cm.Annotations[annWorkerUID] == "" {
		return r.recoverDisk(ctx, cm, "VolumeChanged")
	}
	target, err := r.getTarget(ctx, record)
	if errors.Is(err, errTargetChanged) {
		return r.recoverDisk(ctx, cm, "TargetChanged")
	}
	if err != nil {
		return
	}
	ref := pv.Spec.ClaimRef
	if matchesClaim(ref, target.Namespace, target.Name, target.UID) {
		if target.Status.Phase != core.ClaimBound || target.Spec.VolumeName != pv.Name || prime != nil && prime.Status.Phase != core.ClaimLost {
			return
		}
		cm.Annotations[work.AnnResult] = work.Succeeded
		return r.saveState(ctx, cm)
	}
	if prime == nil || prime.DeletionTimestamp != nil || prime.Status.Phase != core.ClaimBound || !matchesClaim(ref, prime.Namespace, prime.Name, prime.UID) ||
		target.Spec.VolumeName != "" || target.Status.Phase != "" && target.Status.Phase != core.ClaimPending {
		return r.recoverDisk(ctx, cm, "VolumeConflict")
	}
	err = r.checkWork(ctx, cm, record)
	if err != nil {
		return
	}
	data, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/resourceVersion", "value": pv.ResourceVersion},
		{"op": "test", "path": "/metadata/uid", "value": pv.UID},
		{"op": "test", "path": "/spec/claimRef/uid", "value": prime.UID},
		{"op": "replace", "path": "/spec/claimRef", "value": core.ObjectReference{Namespace: target.Namespace, Name: target.Name, UID: target.UID, ResourceVersion: target.ResourceVersion}},
	})
	if err != nil {
		return liberr.Wrap(err)
	}
	_, err = volumes.Patch(ctx, pv.Name, types.JSONPatchType, data, meta.PatchOptions{})
	if err != nil {
		return liberr.Wrap(err)
	}
	return
}

func deleteDiskObject(obj meta.Object) meta.DeleteOptions {
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	return meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &uid, ResourceVersion: &rv}}
}

func (r *VSphereController) deleteCredential(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	secrets := r.Client.CoreV1().Secrets(r.Namespace)
	disk, err := secrets.Get(ctx, work.SecretName(record.TargetUID), meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return nil
	}
	if err != nil || disk.UID == "" || !meta.IsControlledBy(disk, cm) {
		return liberr.New("could not verify protected disk credential")
	}
	err = secrets.Delete(ctx, disk.Name, deleteDiskObject(disk))
	if err != nil && !k8serr.IsNotFound(err) {
		return liberr.New("could not remove protected disk credential")
	}
	return nil
}

const annRetainUntil = "forklift.konveyor.io/offload-retain-until"

func (r *VSphereController) recordCopy(ctx context.Context, cm *core.ConfigMap, pod *core.Pod) (err error) {
	cm.Annotations[work.AnnCopyResult] = string(pod.Status.Phase)
	if pod.Status.Phase == core.PodFailed && cm.Annotations[work.AnnResult] == "" {
		cm.Annotations[work.AnnResult] = work.Failed
	}
	if cm.Annotations[work.AnnRetain] == "true" {
		cm.Annotations[annRetainUntil] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	}
	return r.saveState(ctx, cm)
}

// Wait for graceful termination before removing credentials or the prime.
func (r *VSphereController) stopWorker(ctx context.Context, cm *core.ConfigMap, record *work.Record) (stopped, retained bool, err error) {
	pods := r.Client.CoreV1().Pods(r.Namespace)
	pod, err := pods.Get(ctx, "populate-"+string(record.TargetUID), meta.GetOptions{})
	if k8serr.IsNotFound(err) {
		return true, false, nil
	}
	if err != nil {
		return false, false, liberr.Wrap(err)
	}
	uid := cm.Annotations[annWorkerUID]
	if !meta.IsControlledBy(pod, cm) || pod.UID == "" || uid != "" && string(pod.UID) != uid {
		if cm.Annotations[annRecovery] == "WorkerReplaced" {
			return true, false, nil
		}
		return false, false, liberr.New("offload worker identity changed during cleanup")
	}
	if uid == "" {
		cm.Annotations[annWorkerUID] = string(pod.UID)
		return false, false, r.saveState(ctx, cm)
	}
	if pod.Status.Phase == core.PodFailed || pod.Status.Phase == core.PodSucceeded {
		if cm.Annotations[work.AnnCopyResult] == "" {
			return false, false, r.recordCopy(ctx, cm, pod)
		}
		until, _ := time.Parse(time.RFC3339, cm.Annotations[annRetainUntil])
		if cm.DeletionTimestamp == nil && time.Now().Before(until) {
			return true, true, nil
		}
	}
	if pod.DeletionTimestamp == nil {
		err = pods.Delete(ctx, pod.Name, deleteDiskObject(pod))
		if err != nil && !k8serr.IsNotFound(err) {
			return false, false, liberr.Wrap(err)
		}
	}
	return false, false, nil
}

func (r *VSphereController) cleanupDisk(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	stopped, retained, err := r.stopWorker(ctx, cm, record)
	if err != nil || !stopped {
		return
	}
	err = r.deleteCredential(ctx, cm, record)
	if err != nil {
		return
	}
	_, err = r.Client.CoreV1().Secrets(r.Namespace).Get(ctx, work.SecretName(record.TargetUID), meta.GetOptions{})
	if err == nil {
		return
	}
	if !k8serr.IsNotFound(err) {
		return liberr.New("could not verify disk credential removal")
	}
	prime, err := r.getPrime(ctx, cm, record)
	if err != nil {
		return
	}
	if prime == nil {
		if cm.Annotations[work.AnnCleaned] == "" {
			cm.Annotations[work.AnnCleaned] = "true"
			return r.saveState(ctx, cm)
		}
		if retained {
			return
		}
		return r.retireWork(ctx, cm, record)
	}
	pods := r.Client.CoreV1().Pods(r.Namespace)
	binder, err := pods.Get(ctx, "bind-"+string(prime.UID), meta.GetOptions{})
	if err == nil {
		if !meta.IsControlledBy(binder, prime) {
			return liberr.New("prime binder owner changed")
		}
		err = pods.Delete(ctx, binder.Name, deleteDiskObject(binder))
		if err != nil && !k8serr.IsNotFound(err) {
			return liberr.Wrap(err)
		}
		return nil
	}
	if !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}
	err = nil
	if cm.Annotations[annRecovery] == "WorkerLost" || cm.Annotations[annRecovery] == "WorkerReplaced" {
		// The array may still be writing. Leave the volume for operator recovery.
		return nil
	}
	if prime.Spec.VolumeName != "" {
		pv, readErr := r.Client.CoreV1().PersistentVolumes().Get(ctx, prime.Spec.VolumeName, meta.GetOptions{})
		if k8serr.IsNotFound(readErr) && prime.Status.Phase == core.ClaimLost {
			// Namespace deletion can reclaim the PV before we observe the target.
			return r.deletePrime(ctx, prime)
		}
		if readErr != nil {
			return liberr.Wrap(readErr)
		}
		if uid := cm.Annotations[annPVUID]; uid != "" && uid != string(pv.UID) {
			return liberr.New("offload volume replaced during cleanup")
		}
		if matchesClaim(pv.Spec.ClaimRef, record.Target.Namespace, record.Target.Name, record.TargetUID) {
			if prime.Status.Phase != core.ClaimLost {
				return
			}
			if pv.Status.Phase != core.VolumeReleased {
				target, readErr := r.Client.CoreV1().PersistentVolumeClaims(record.Target.Namespace).Get(ctx, record.Target.Name, meta.GetOptions{})
				if readErr != nil {
					return liberr.Wrap(readErr)
				}
				if target.UID != record.TargetUID || target.Status.Phase != core.ClaimBound || target.Spec.VolumeName != pv.Name {
					return
				}
			}
		} else if cm.Annotations[work.AnnResult] == work.Succeeded || !matchesClaim(pv.Spec.ClaimRef, prime.Namespace, prime.Name, prime.UID) {
			return liberr.New("offload volume ownership uncertain")
		} else if cm.Annotations[work.AnnCopyResult] == work.Succeeded {
			// Invalidate any rebind patch prepared before cancellation. Handoff
			// reads work again after reading the PV, preventing a stale retry.
			if pv.Annotations == nil {
				pv.Annotations = map[string]string{}
			}
			pv.Annotations[work.AnnCancel] = string(cm.UID)
			_, err = r.Client.CoreV1().PersistentVolumes().Update(ctx, pv, meta.UpdateOptions{})
			if err != nil {
				return liberr.Wrap(err)
			}
		}
	}
	return r.deletePrime(ctx, prime)
}

func (r *VSphereController) deletePrime(ctx context.Context, prime *core.PersistentVolumeClaim) (err error) {
	err = r.Client.CoreV1().PersistentVolumeClaims(r.Namespace).Delete(ctx, prime.Name, deleteDiskObject(prime))
	if err != nil && !k8serr.IsNotFound(err) {
		return liberr.Wrap(err)
	}
	return nil
}
