package testutil

import (
	reg "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Install builds the protected resources required to exercise offload admission.
func Install(namespace string) []client.Object {
	return []client.Object{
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
		&core.ConfigMap{ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: "forklift-offload-release"}, Data: map[string]string{"enabled": "true"}},
	}
}
