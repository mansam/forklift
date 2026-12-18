package offload

import (
	"context"
	"regexp"
	"strings"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

var pinnedImage = regexp.MustCompile("^[^@[:space:]]+@sha256:[0-9a-f]{64}$")

// The administrator attests this combination of images after testing the release.
// Recheck live revisions and rollout status before trusting the attestation.
func checkDeployments(ctx context.Context, c client.Reader, ns string, releaseData map[string]string) (err error) {
	svc := &core.Service{}
	service := settings.Lookup("OFFLOAD_API_SERVICE", "forklift-api")
	err = GetReference(ctx, c, client.ObjectKey{Namespace: ns, Name: service}, svc)
	if err != nil {
		return
	}
	if svc.DeletionTimestamp != nil || svc.Spec.Selector["service"] != service || svc.Spec.Selector["app"] == "" ||
		len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Protocol != core.ProtocolTCP || svc.Spec.Ports[0].Port != 443 ||
		svc.Spec.Ports[0].TargetPort != intstr.FromInt32(8443) {
		return liberr.New("offload requires the installed admission Service")
	}
	if !pinnedImage.MatchString(releaseData["workerImage"]) || releaseData["planServiceAccount"] == "" {
		return liberr.New("offload requires a pinned worker image and Plan writer")
	}
	for _, component := range []string{"api", "plan", "populator"} {
		dep := &apps.Deployment{}
		err = GetReference(ctx, c, client.ObjectKey{Namespace: ns, Name: releaseData[component+"Deployment"]}, dep)
		if err != nil {
			return
		}
		if dep.DeletionTimestamp != nil || !version(dep).matches(releaseData[component+"Revision"]) || !rolledOut(dep) {
			return liberr.New("verify the approved offload Deployment and complete its rollout", "component", component)
		}
		pod := &dep.Spec.Template.Spec
		if len(pod.Containers) == 0 || !pinnedImage.MatchString(releaseData[component+"Image"]) || pod.Containers[0].Image != releaseData[component+"Image"] {
			return liberr.New("offload requires the approved digest-pinned image", "component", component)
		}
		env := pod.Containers[0].Env
		if !configured(env, "OFFLOAD_API_SERVICE", service) {
			return liberr.New("offload admission service mismatch", "component", component)
		}
		switch component {
		case "api":
			if pod.ServiceAccountName != "forklift-api" || !configured(env, "OFFLOAD_CONTROLLER_SERVICE_ACCOUNT", releaseData["planServiceAccount"]) ||
				!labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(dep.Spec.Template.Labels)) {
				return liberr.New("verify the offload API Service selector and controller identities")
			}
		case "plan":
			if pod.ServiceAccountName != releaseData["planServiceAccount"] || !configured(env, "OFFLOAD_CONTROLLER_SERVICE_ACCOUNT", pod.ServiceAccountName) ||
				!configured(env, settings.FeatureCopyOffload, "true") {
				return liberr.New("verify the offload Plan controller identity and feature flag")
			}
		case "populator":
			if pod.ServiceAccountName != "forklift-populator-controller" || !configured(env, settings.HostLeaseNamespace, releaseData["leaseNamespace"]) ||
				!configured(env, "VSPHERE_COPY_OFFLOAD_POPULATOR_IMAGE", releaseData["workerImage"]) {
				return liberr.New("verify the offload populator identity, worker image and Lease namespace")
			}
		}
	}
	return
}

func rolledOut(d *apps.Deployment) bool {
	replicas := ptr.Deref(d.Spec.Replicas, 0)
	s := &d.Status
	return !d.Spec.Paused && replicas > 0 && d.Generation == s.ObservedGeneration && s.Replicas == replicas &&
		s.ReadyReplicas == replicas && s.UpdatedReplicas == replicas && s.AvailableReplicas == replicas &&
		s.UnavailableReplicas == 0 && ptr.Deref(s.TerminatingReplicas, 0) == 0
}

// Require a single explicit value. It takes precedence over envFrom.
func configured(env []core.EnvVar, name, value string) bool {
	found := false
	for _, v := range env {
		if v.Name != name {
			continue
		}
		if found || value == "" || v.Value != value || v.ValueFrom != nil {
			return false
		}
		found = true
	}
	return found
}

func checkIdentity(ctx context.Context, c client.Reader, ns, target string, releaseData map[string]string) (err error) {
	worker := &core.ServiceAccount{}
	err = GetReference(ctx, c, client.ObjectKey{Namespace: ns, Name: "forklift-populator"}, worker)
	if err != nil {
		return
	}
	if worker.DeletionTimestamp != nil || worker.UID == "" || string(worker.UID) != releaseData["workerUID"] ||
		ptr.Deref(worker.AutomountServiceAccountToken, true) {
		return liberr.New("verify the protected offload worker ServiceAccount")
	}
	name := releaseData["leaseNamespace"]
	if name == ns || name == target || name == "default" || strings.HasPrefix(name, "kube-") ||
		strings.HasPrefix(name, "openshift-") || len(k8svalidation.IsDNS1123Label(name)) != 0 {
		return liberr.New("offload requires a dedicated rescan Lease namespace separate from the migration target")
	}
	pool := &core.Namespace{}
	err = GetReference(ctx, c, client.ObjectKey{Name: name}, pool)
	if err != nil {
		return
	}
	if pool.DeletionTimestamp != nil || pool.UID == "" || string(pool.UID) != releaseData["leaseUID"] ||
		pool.Labels["forklift.konveyor.io/rescan-for"] != ns {
		return liberr.New("verify the protected offload rescan namespace")
	}
	return
}

// RequireWorkerReady checks the live installation and the dispatcher's own settings.
func RequireWorkerReady(ctx context.Context, c client.Reader, namespace, target, image, pool string) (err error) {
	releaseData, err := checkRelease(ctx, c, target)
	if err != nil {
		return
	}
	if namespace != settings.ControllerNamespace() || image != releaseData["workerImage"] || pool != releaseData["leaseNamespace"] {
		return liberr.New("offload dispatcher settings do not match the approved release")
	}
	return
}
