package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

func resolveFixtureVolume(ctx context.Context, client kubernetes.Interface, namespace, name, storageClass, vendor, image string) (claim *core.PersistentVolumeClaim, argument string, err error) {
	sc, err := client.StorageV1().StorageClasses().Get(ctx, storageClass, meta.GetOptions{})
	if err != nil {
		return
	}
	if sc.DeletionTimestamp != nil || sc.Provisioner == "" {
		err = errors.New("invalid fixture storage class")
		return
	}
	claim, err = client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, meta.GetOptions{})
	if err != nil {
		return
	}
	if claim.UID == "" || claim.DeletionTimestamp != nil || ptr.Deref(claim.Spec.StorageClassName, "") != sc.Name {
		err = errors.New("fixture claim is missing or uses a different storage class")
		return
	}
	if claim.Status.Phase != core.ClaimBound {
		if ptr.Deref(sc.VolumeBindingMode, storage.VolumeBindingImmediate) == storage.VolumeBindingWaitForFirstConsumer {
			err = ensureFixtureConsumer(ctx, client, claim, image)
			if err != nil {
				return
			}
		}
		uid := claim.UID
		err = wait.PollUntilContextTimeout(ctx, time.Second, 10*time.Minute, true, func(ctx context.Context) (bool, error) {
			current, getErr := client.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, meta.GetOptions{})
			if getErr != nil {
				return false, getErr
			}
			if current.UID != uid || current.DeletionTimestamp != nil || current.Status.Phase == core.ClaimLost {
				return false, errors.New("fixture claim was replaced or lost")
			}
			claim = current
			return claim.Status.Phase == core.ClaimBound, nil
		})
		if err != nil {
			return
		}
	}
	if claim.Spec.VolumeName == "" {
		err = errors.New("fixture claim has no volume name")
		return
	}
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, meta.GetOptions{})
	if err != nil {
		return
	}
	ref := pv.Spec.ClaimRef
	if pv.DeletionTimestamp != nil || pv.UID == "" || pv.Status.Phase != core.VolumeBound || pv.Spec.StorageClassName != sc.Name ||
		ptr.Deref(pv.Spec.VolumeMode, core.PersistentVolumeFilesystem) != ptr.Deref(claim.Spec.VolumeMode, core.PersistentVolumeFilesystem) {
		err = errors.New("fixture volume is no longer bound with the expected class and mode")
		return
	}
	if ref == nil || ref.Name != name || ref.Namespace != namespace || ref.UID != claim.UID {
		err = errors.New("fixture volume belongs to a different claim")
		return
	}
	csi := pv.Spec.CSI
	if csi == nil || csi.Driver != sc.Provisioner || strings.TrimSpace(csi.VolumeHandle) == "" {
		err = errors.New("certification requires a CSI volume")
		return
	}
	attributes := map[string]string{}
	keys := map[string][]string{
		"powerflex":  {"Name"},
		"powerstore": {"Name", "Protocol"},
		"infinibox":  {"Name", "storage_protocol"},
		"ontap":      {"internalID", "internalName"},
	}
	if ptr.Deref(claim.Spec.VolumeMode, core.PersistentVolumeFilesystem) == core.PersistentVolumeFilesystem {
		keys["pureFlashArray"] = []string{"backend", "pure_nfs_endpoint", "pure_nfs_server"}
	}
	for _, key := range keys[vendor] {
		if value := csi.VolumeAttributes[key]; value != "" {
			attributes[key] = value
		}
	}
	switch vendor {
	case "powerflex", "powerstore", "infinibox":
		if strings.TrimSpace(attributes["Name"]) == "" {
			err = errors.New("fixture volume requires the vendor Name attribute")
			return
		}
	case "ontap":
		if strings.TrimSpace(attributes["internalID"]) == "" && strings.TrimSpace(attributes["internalName"]) == "" {
			err = errors.New("fixture volume requires an ONTAP internalID or internalName")
			return
		}
	}
	data, err := json.Marshal(struct {
		Name             string            `json:"name"`
		VolumeHandle     string            `json:"volumeHandle"`
		VolumeAttributes map[string]string `json:"volumeAttributes,omitempty"`
	}{pv.Name, csi.VolumeHandle, attributes})
	if err != nil {
		return
	}
	argument = "--target-volume=" + base64.StdEncoding.EncodeToString(data)
	return
}

func ensureFixtureConsumer(ctx context.Context, client kubernetes.Interface, claim *core.PersistentVolumeClaim, image string) (err error) {
	pods := client.CoreV1().Pods(claim.Namespace)
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name: "bind-" + string(claim.UID), Namespace: claim.Namespace,
			OwnerReferences: []meta.OwnerReference{{
				APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: claim.Name, UID: claim.UID, Controller: ptr.To(true),
			}},
		},
		Spec: core.PodSpec{
			RestartPolicy:                core.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			Volumes:                      []core.Volume{{Name: "target", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}}}},
			Containers:                   []core.Container{{Name: "bind", Image: image, Args: []string{"--version"}}},
		},
	}
	_, err = pods.Create(ctx, pod, meta.CreateOptions{})
	if k8serr.IsAlreadyExists(err) {
		pod, err = pods.Get(ctx, pod.Name, meta.GetOptions{})
		if err == nil && (!meta.IsControlledBy(pod, claim) || pod.Status.Phase == core.PodFailed) {
			err = errors.New("invalid first consumer for fixture claim")
		}
	}
	return
}
