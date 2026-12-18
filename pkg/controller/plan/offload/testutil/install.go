package testutil

import (
	reg "k8s.io/api/admissionregistration/v1"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WorkerImage identifies the synthetic worker in the approved release.
const WorkerImage = "test.invalid/worker@sha256:fc687080d65d02bc23feb53a94216245b9fae6607bd1862569c5fe34776c87d0"

// Install builds the protected resources required to exercise offload admission.
func Install(namespace string) []client.Object {
	objects := []client.Object{
		&reg.ValidatingWebhookConfiguration{
			ObjectMeta: meta.ObjectMeta{Name: "forklift-api-offload", UID: "installed", Generation: 1},
			Webhooks: []reg.ValidatingWebhook{{
				Name:          "offload.forklift.konveyor.io",
				FailurePolicy: ptr.To(reg.Fail),
				ClientConfig: reg.WebhookClientConfig{
					CABundle: []byte("synthetic"),
					Service:  &reg.ServiceReference{Namespace: namespace, Name: "forklift-api", Path: ptr.To("/offload-validate"), Port: ptr.To(int32(443))},
				},
				Rules: []reg.RuleWithOperations{{
					Operations: []reg.OperationType{reg.Create, reg.Update},
					Rule: reg.Rule{
						APIGroups: []string{"forklift.konveyor.io"}, APIVersions: []string{"v1beta1"},
						Resources: []string{"storagemaps", "plans", "migrations", "vspherexcopyvolumepopulators"},
					},
				}},
			}},
		},
		&core.ConfigMap{ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: "forklift-offload-release"}, Immutable: ptr.To(true), Data: map[string]string{
			"workerUID": "worker", "leaseUID": "pool",
			"workerImage": WorkerImage, "planServiceAccount": "forklift-controller", "leaseNamespace": "custom-locks",
			"validatingRevision": "installed:1", "mutatingRevision": "mutator:1",
			"enabled": "true", "protocol": "v1",
			"cleanupSHA256":    "406ec002ef21e4eb18966010d07d460ffc4ad98dbd896249922a17d9eb1c5c18",
			"acceptanceSHA256": "ede0322ce70be4638f6d653c10aaa34b947e1cc3fb1ce980894b3bca78c55389",
		}},
	}
	objects = append(objects,
		&core.ServiceAccount{ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: "forklift-populator", UID: "worker"}, AutomountServiceAccountToken: ptr.To(false)},
		&core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "custom-locks", UID: "pool", Labels: map[string]string{"forklift.konveyor.io/rescan-for": namespace}}})
	d := objects[1].(*core.ConfigMap).Data
	labels := map[string]string{"app": "forklift", "service": "forklift-api"}
	objects = append(objects, &core.Service{ObjectMeta: meta.ObjectMeta{Name: "forklift-api", Namespace: namespace}, Spec: core.ServiceSpec{Selector: labels, Ports: []core.ServicePort{{Port: 443, Protocol: core.ProtocolTCP, TargetPort: intstr.FromInt32(8443)}}}})
	for name, sa := range map[string]string{"api": "forklift-api", "plan": "forklift-controller", "populator": "forklift-populator-controller"} {
		d[name+"Deployment"] = sa
		d[name+"Revision"] = sa + ":1"
		d[name+"Image"] = "test.invalid/" + name + "@sha256:0de64a830b1d5abbc2eb97ef62d880997286c3d6005b515945015c4053988df3"
		env := []core.EnvVar{{Name: "OFFLOAD_API_SERVICE", Value: "forklift-api"}}
		if name == "populator" {
			env = append(env, core.EnvVar{Name: "VSPHERE_COPY_OFFLOAD_POPULATOR_IMAGE", Value: WorkerImage}, core.EnvVar{Name: "HOST_LEASE_NAMESPACE", Value: "custom-locks"})
		} else {
			env = append(env, core.EnvVar{Name: "OFFLOAD_CONTROLLER_SERVICE_ACCOUNT", Value: "forklift-controller"})
			if name == "plan" {
				env = append(env, core.EnvVar{Name: "FEATURE_COPY_OFFLOAD", Value: "true"})
			}
		}
		deploy := &apps.Deployment{
			ObjectMeta: meta.ObjectMeta{Name: sa, Namespace: namespace, UID: types.UID(sa), Generation: 1},
			Spec: apps.DeploymentSpec{Replicas: ptr.To(int32(1)), Template: core.PodTemplateSpec{
				Spec: core.PodSpec{ServiceAccountName: sa, Containers: []core.Container{{Image: d[name+"Image"], Env: env}}}}},
			Status: apps.DeploymentStatus{Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1, ObservedGeneration: 1},
		}
		if name == "api" {
			deploy.Spec.Template.Labels = labels
		}
		objects = append(objects, deploy)
	}
	w := objects[0].(*reg.ValidatingWebhookConfiguration).DeepCopy().Webhooks[0]
	w.ClientConfig.Service.Path = ptr.To("/offload-mutate")
	w.Rules[0].Resources = w.Rules[0].Resources[:3]
	return append(objects, &reg.MutatingWebhookConfiguration{
		ObjectMeta: meta.ObjectMeta{Name: "forklift-api-offload", UID: "mutator", Generation: 1},
		Webhooks:   []reg.MutatingWebhook{{Name: w.Name, FailurePolicy: w.FailurePolicy, ClientConfig: w.ClientConfig, Rules: w.Rules}},
	})
}
