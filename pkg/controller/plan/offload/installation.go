package offload

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"

	reg "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
)

var evidence = regexp.MustCompile("^[0-9a-f]{64}$")

// RequireReady checks the release administrator's switch and installed protection.
func RequireReady(c client.Reader) (err error) {
	_, err = checkRelease(context.TODO(), c, "")
	return
}

func checkRelease(ctx context.Context, c client.Reader, target string) (releaseData map[string]string, err error) {
	ns := settings.ControllerNamespace()
	if ns == "" {
		return nil, liberr.New("offload requires the controller namespace")
	}
	release := &core.ConfigMap{}
	err = GetReference(ctx, c, client.ObjectKey{Namespace: ns, Name: "forklift-offload-release"}, release)
	if errors.Is(err, ErrUnavailable) {
		return
	}
	if err != nil {
		return nil, liberr.New("vSphere offload is paused pending release verification")
	}
	releaseData = release.Data
	if release.DeletionTimestamp != nil || !ptr.Deref(release.Immutable, false) ||
		releaseData["enabled"] != "true" || releaseData["protocol"] != "v1" ||
		!evidence.MatchString(releaseData["cleanupSHA256"]) || !evidence.MatchString(releaseData["acceptanceSHA256"]) {
		return nil, liberr.New("vSphere offload is paused pending release verification")
	}
	validator, err := installation(ctx, c)
	if err != nil {
		return
	}
	mutator := &reg.MutatingWebhookConfiguration{}
	err = GetReference(ctx, c, client.ObjectKey{Name: "forklift-api-offload"}, mutator)
	if err != nil {
		return
	}
	if mutator.DeletionTimestamp != nil || len(mutator.Webhooks) != 1 ||
		!validator.matches(releaseData["validatingRevision"]) || !version(mutator).matches(releaseData["mutatingRevision"]) {
		return nil, liberr.New("offload admission changed, verify and approve the installation again")
	}
	w := &mutator.Webhooks[0]
	if len(w.MatchConditions) > 0 || !emptySelector(w.NamespaceSelector) || !emptySelector(w.ObjectSelector) ||
		!coversOffload(w.ClientConfig, w.FailurePolicy, w.Rules, "/offload-mutate") {
		return nil, liberr.New("vSphere offload requires fail-closed mutating admission")
	}
	err = checkIdentity(ctx, c, ns, target, releaseData)
	if err != nil {
		return
	}
	err = checkDeployments(ctx, c, ns, releaseData)
	return
}

func (r revision) matches(value string) bool {
	return r.UID != "" && r.Generation > 0 && value == string(r.UID)+":"+strconv.FormatInt(r.Generation, 10)
}

// A replacement or change of the validating configuration invalidates prior
// approvals, including objects written while enforcement was absent.
func installation(ctx context.Context, c client.Reader) (id revision, err error) {
	cfg := &reg.ValidatingWebhookConfiguration{}
	err = GetReference(ctx, c, client.ObjectKey{Name: "forklift-api-offload"}, cfg)
	if err != nil {
		return
	}
	if cfg.UID == "" || cfg.Generation == 0 || cfg.DeletionTimestamp != nil || len(cfg.Webhooks) != 1 {
		return id, liberr.New("missing active offload validation webhook")
	}
	w := &cfg.Webhooks[0]
	if len(w.MatchConditions) > 0 || !emptySelector(w.NamespaceSelector) || !emptySelector(w.ObjectSelector) ||
		!coversOffload(w.ClientConfig, w.FailurePolicy, w.Rules, "/offload-validate") {
		return id, liberr.New("vSphere offload requires fail-closed admission on the installed API service")
	}
	return version(cfg), nil
}

func coversOffload(cfg reg.WebhookClientConfig, policy *reg.FailurePolicyType, rules []reg.RuleWithOperations, path string) bool {
	ns := settings.ControllerNamespace()
	svc := cfg.Service
	if ns == "" || svc == nil || svc.Namespace != ns || svc.Name != settings.Lookup("OFFLOAD_API_SERVICE", "forklift-api") ||
		ptr.Deref(svc.Path, "") != path || ptr.Deref(svc.Port, 0) != 443 || len(cfg.CABundle) == 0 ||
		ptr.Deref(policy, reg.Ignore) != reg.Fail || len(rules) != 1 {
		return false
	}
	rule := rules[0]
	if ptr.Deref(rule.Scope, reg.AllScopes) == reg.ClusterScope || !slices.Contains(rule.Operations, reg.Create) || !slices.Contains(rule.Operations, reg.Update) ||
		!slices.Contains(rule.APIGroups, api.SchemeGroupVersion.Group) || !slices.Contains(rule.APIVersions, api.SchemeGroupVersion.Version) {
		return false
	}
	for _, resource := range []string{"storagemaps", "plans", "migrations"} {
		if !slices.Contains(rule.Resources, resource) {
			return false
		}
	}
	return path == "/offload-mutate" || slices.Contains(rule.Resources, api.VSphereXcopyVolumePopulatorResource)
}

func emptySelector(s *meta.LabelSelector) bool {
	return s == nil || len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0
}
