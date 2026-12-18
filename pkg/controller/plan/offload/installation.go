package offload

import (
	"context"
	"slices"

	reg "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

// RequireReady checks the release administrator's switch and installed protection.
func RequireReady(c client.Reader) (err error) {
	ns := settings.ControllerNamespace()
	if ns == "" {
		return liberr.New("offload requires the controller namespace")
	}
	release := &core.ConfigMap{}
	err = c.Get(context.TODO(), client.ObjectKey{Namespace: ns, Name: "forklift-offload-release"}, release)
	if err != nil || release.DeletionTimestamp != nil || release.Data["enabled"] != "true" {
		return liberr.New("vSphere offload is paused pending release verification")
	}
	_, err = installation(c)
	return
}

// A replacement or change of the validating configuration invalidates prior
// approvals, including objects written while enforcement was absent.
func installation(c client.Reader) (id revision, err error) {
	cfg := &reg.ValidatingWebhookConfiguration{}
	err = c.Get(context.TODO(), client.ObjectKey{Name: "forklift-api-offload"}, cfg)
	if err != nil {
		return id, liberr.Wrap(err)
	}
	if cfg.UID == "" || cfg.Generation == 0 || cfg.DeletionTimestamp != nil || len(cfg.Webhooks) != 1 || !coversOffload(&cfg.Webhooks[0]) {
		return id, liberr.New("vSphere offload requires fail-closed admission on the installed API service")
	}
	return version(cfg), nil
}

func coversOffload(w *reg.ValidatingWebhook) bool {
	ns := settings.ControllerNamespace()
	svc := w.ClientConfig.Service
	if ns == "" || svc == nil || svc.Namespace != ns || svc.Name != settings.Lookup("OFFLOAD_API_SERVICE", "forklift-api") ||
		ptr.Deref(svc.Path, "") != "/offload-validate" || ptr.Deref(svc.Port, 0) != 443 || len(w.ClientConfig.CABundle) == 0 ||
		ptr.Deref(w.FailurePolicy, reg.Ignore) != reg.Fail || len(w.MatchConditions) > 0 ||
		!emptySelector(w.NamespaceSelector) || !emptySelector(w.ObjectSelector) || len(w.Rules) != 1 {
		return false
	}
	rule := w.Rules[0]
	if ptr.Deref(rule.Scope, reg.AllScopes) == reg.ClusterScope || !slices.Contains(rule.Operations, reg.Create) || !slices.Contains(rule.Operations, reg.Update) ||
		!slices.Contains(rule.APIGroups, api.SchemeGroupVersion.Group) || !slices.Contains(rule.APIVersions, api.SchemeGroupVersion.Version) {
		return false
	}
	for _, resource := range []string{"storagemaps", "plans", "migrations", api.VSphereXcopyVolumePopulatorResource} {
		if !slices.Contains(rule.Resources, resource) {
			return false
		}
	}
	return true
}

func emptySelector(s *meta.LabelSelector) bool {
	return s == nil || len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0
}
