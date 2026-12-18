package populator_machinery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	scheduling "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/utils/ptr"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// VSphereWorkerServiceAccount is the installed identity for vSphere consumers.
const VSphereWorkerServiceAccount = "forklift-populator"

// VSphereVolumeResolver checks a prime against the approved storage class and vendor.
type VSphereVolumeResolver struct {
	Client       kubernetes.Interface
	StorageClass *storage.StorageClass
	Vendor       api.StorageVendorProduct
	Image        string
}

// VSphereVolume keeps the live PV for controller handoff and the limited worker input.
type VSphereVolume struct {
	PV       *core.PersistentVolume
	Argument string
}

// EnsureBound resolves the verified prime's CSI volume for a vSphere worker.
// A nil result with no error means the caller must wait for a binding event.
func (r *VSphereVolumeResolver) EnsureBound(ctx context.Context, prime *core.PersistentVolumeClaim, node *core.Node) (result *VSphereVolume, err error) {
	sc := r.StorageClass
	if sc == nil || sc.Name == "" || sc.Provisioner == "" || sc.DeletionTimestamp != nil {
		err = liberr.New("a live CSI storage class is required")
		return
	}
	if prime == nil || prime.UID == "" {
		err = liberr.New("a prime claim UID is required")
		return
	}
	claim, err := r.Client.CoreV1().PersistentVolumeClaims(prime.Namespace).Get(ctx, prime.Name, meta.GetOptions{})
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	if claim.UID != prime.UID || claim.DeletionTimestamp != nil || ptr.Deref(claim.Spec.StorageClassName, "") != sc.Name {
		err = liberr.New("prime claim identity or storage class changed")
		return
	}
	delayed := ptr.Deref(sc.VolumeBindingMode, storage.VolumeBindingImmediate) == storage.VolumeBindingWaitForFirstConsumer
	if delayed && (node == nil || node.Name == "" || node.Name != claim.Annotations[annSelectedNode] || !r.matchesTopology(node)) {
		err = liberr.New("prime does not match the selected node")
		return
	}
	if claim.Status.Phase == "" || claim.Status.Phase == core.ClaimPending {
		if delayed && claim.Spec.VolumeName == "" {
			err = r.ensureFirstConsumer(ctx, claim, node.Name)
		}
		return
	}
	if claim.Status.Phase != core.ClaimBound || claim.Spec.VolumeName == "" {
		err = liberr.New("prime claim has no bound volume")
		return
	}
	pv, err := r.Client.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, meta.GetOptions{})
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	if pv.UID == "" || pv.DeletionTimestamp != nil || pv.Status.Phase != core.VolumeBound {
		err = liberr.New("prime volume is no longer bound")
		return
	}
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.UID != claim.UID || ref.Namespace != claim.Namespace || ref.Name != claim.Name {
		err = liberr.New("prime volume has an inconsistent claim reference")
		return
	}
	if pv.Spec.StorageClassName != sc.Name || ptr.Deref(pv.Spec.VolumeMode, core.PersistentVolumeFilesystem) != ptr.Deref(claim.Spec.VolumeMode, core.PersistentVolumeFilesystem) {
		err = liberr.New("prime volume has an unexpected storage class or mode")
		return
	}
	if delayed && pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
		matched, matchErr := scheduling.MatchNodeSelectorTerms(node, pv.Spec.NodeAffinity.Required)
		if matchErr != nil {
			err = liberr.Wrap(matchErr)
			return
		}
		if !matched {
			err = liberr.New("prime volume cannot be used on the selected node")
			return
		}
	}
	csi := pv.Spec.CSI
	if csi == nil || csi.Driver != sc.Provisioner || strings.TrimSpace(csi.VolumeHandle) == "" {
		err = liberr.New("prime requires the expected CSI driver and a nonempty volume handle")
		return
	}
	attributes, err := r.volumeAttributes(csi.VolumeAttributes, ptr.Deref(pv.Spec.VolumeMode, core.PersistentVolumeFilesystem))
	if err != nil {
		return
	}
	payload, err := json.Marshal(struct {
		Name             string            `json:"name"`
		VolumeHandle     string            `json:"volumeHandle"`
		VolumeAttributes map[string]string `json:"volumeAttributes,omitempty"`
	}{pv.Name, csi.VolumeHandle, attributes})
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	// Preserve literal CSI values even if they contain kubelet variable references.
	result = &VSphereVolume{PV: pv, Argument: "--target-volume=" + base64.StdEncoding.EncodeToString(payload)}
	return
}

func (r *VSphereVolumeResolver) volumeAttributes(source map[string]string, mode core.PersistentVolumeMode) (attributes map[string]string, err error) {
	var keys []string
	switch r.Vendor {
	case api.StorageVendorProductPowerFlex, api.StorageVendorProductPowerStore, api.StorageVendorProductInfinibox:
		if strings.TrimSpace(source["Name"]) == "" {
			err = liberr.New("prime volume is missing the vendor Name attribute")
			return
		}
		keys = []string{"Name"}
		switch r.Vendor {
		case api.StorageVendorProductPowerStore:
			keys = append(keys, "Protocol")
		case api.StorageVendorProductInfinibox:
			keys = append(keys, "storage_protocol")
		}
	case api.StorageVendorProductOntap:
		if strings.TrimSpace(source["internalID"]) == "" && strings.TrimSpace(source["internalName"]) == "" {
			err = liberr.New("prime volume is missing the ONTAP internalID or internalName")
			return
		}
		keys = []string{"internalID", "internalName"}
	case api.StorageVendorProductPureFlashArray:
		if mode == core.PersistentVolumeFilesystem {
			keys = []string{"backend", "pure_nfs_endpoint", "pure_nfs_server"}
		}
	}
	attributes = make(map[string]string, len(keys))
	for _, key := range keys {
		if value := source[key]; value != "" {
			attributes[key] = value
		}
	}
	return
}

// GetSelectedNode waits for the target consumer's selection for delayed binding.
// Immediate binding is ready without a node.
func (r *VSphereVolumeResolver) GetSelectedNode(ctx context.Context, target *core.PersistentVolumeClaim) (node *core.Node, ready bool, err error) {
	if r.StorageClass == nil || r.StorageClass.DeletionTimestamp != nil {
		err = liberr.New("a live storage class is required")
		return
	}
	if ptr.Deref(r.StorageClass.VolumeBindingMode, storage.VolumeBindingImmediate) != storage.VolumeBindingWaitForFirstConsumer {
		ready = true
		return
	}
	name := target.Annotations[annSelectedNode]
	if name == "" {
		return
	}
	selected, err := r.Client.CoreV1().Nodes().Get(ctx, name, meta.GetOptions{})
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	if selected.DeletionTimestamp != nil || selected.Spec.Unschedulable || !r.matchesTopology(selected) {
		err = liberr.New("target node is unavailable or outside the storage class topology")
		return
	}
	return selected, true, nil
}

func (r *VSphereVolumeResolver) matchesTopology(node *core.Node) bool {
	terms := r.StorageClass.AllowedTopologies
	for _, term := range terms {
		matched := len(term.MatchLabelExpressions) > 0
		for _, expression := range term.MatchLabelExpressions {
			value, found := node.Labels[expression.Key]
			if !found || !slices.Contains(expression.Values, value) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return len(terms) == 0
}

// A scheduler-visible PVC reference is sufficient for first-consumer binding.
// The container has neither a mount nor credentials and exits immediately.
func (r *VSphereVolumeResolver) ensureFirstConsumer(ctx context.Context, claim *core.PersistentVolumeClaim, node string) (err error) {
	pods := r.Client.CoreV1().Pods(claim.Namespace)
	name := "bind-" + string(claim.UID)
	pod, err := pods.Get(ctx, name, meta.GetOptions{})
	if err == nil {
		if !meta.IsControlledBy(pod, claim) || pod.Status.Phase == core.PodFailed {
			err = liberr.New("invalid first consumer for the prime claim")
		}
		return
	}
	if !k8serr.IsNotFound(err) {
		err = liberr.Wrap(err)
		return
	}
	pod = &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name: name, Namespace: claim.Namespace,
			OwnerReferences: []meta.OwnerReference{{
				APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: claim.Name, UID: claim.UID, Controller: ptr.To(true),
			}},
		},
		Spec: core.PodSpec{
			ServiceAccountName:           VSphereWorkerServiceAccount,
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			RestartPolicy:                core.RestartPolicyNever,
			Affinity:                     selectedNodeAffinity(node),
			SecurityContext: &core.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(qemuGroup)),
				SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
			},
			Volumes: []core.Volume{{
				Name:         populatorPodVolumeName,
				VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name}},
			}},
			Containers: []core.Container{{
				Name: "bind", Image: r.Image, Args: []string{"--version"},
				SecurityContext: &core.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &core.Capabilities{Drop: []core.Capability{"ALL"}},
				},
			}},
		},
	}
	_, err = pods.Create(ctx, pod, meta.CreateOptions{})
	if err != nil {
		err = liberr.Wrap(err)
	}
	return
}

func selectedNodeAffinity(node string) *core.Affinity {
	placement := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{{
		MatchFields: []core.NodeSelectorRequirement{{Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{node}}},
	}}}

	return &core.Affinity{NodeAffinity: &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: placement}}
}
