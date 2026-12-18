package work

import (
	"context"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// MatchesMigration permits admitted cutover and cancellation edits for
// other VMs. Live approval still covers the complete current Migration spec.
func (r *Record) MatchesMigration(m *api.Migration) bool {
	return r.Migration.UID == m.UID && r.Migration.Namespace == m.Namespace && r.Migration.Name == m.Name && !m.Spec.ResumeConversion && !m.Spec.Canceled(ref.Ref{ID: r.Spec.VmId})
}

// ValidateApproval rechecks the live authorization chain against this disk.
// Administrator-managed credentials may be replaced at their approved names.
func (r *Record) ValidateApproval(ctx context.Context, c client.Reader) (err error) {
	p, m, err := offload.LoadApprovedPlan(ctx, c,
		client.ObjectKey{Namespace: r.Plan.Namespace, Name: r.Plan.Name},
		client.ObjectKey{Namespace: r.Migration.Namespace, Name: r.Migration.Name})
	if err != nil {
		return
	}
	if Ref(p) != r.Plan || !r.MatchesMigration(m) || Ref(p.Map.Storage) != r.StorageMap ||
		Ref(p.Provider.Source) != r.Source || Ref(p.Provider.Destination) != r.Destination || p.Spec.TargetNamespace != r.Target.Namespace {
		return liberr.New("offload registration requires fresh approval")
	}
	provider, err := p.Provider.Source.SecretKey()
	if err != nil || provider != r.ProviderSecret || !r.matchesStorage(p.Map.Storage) {
		return liberr.New("registered offload credential references changed")
	}
	keys := []client.ObjectKey{provider}
	switch r.CloneMethod {
	case api.ESXiCloneMethodAPI:
		host := &api.Host{}
		err = offload.GetReference(ctx, c, client.ObjectKey{Namespace: r.Host.Namespace, Name: r.Host.Name}, host)
		if err != nil {
			return
		}
		if Ref(host) != r.Host || host.DeletionTimestamp != nil || !host.Status.HasCondition(libcnd.Ready) ||
			host.Status.ObservedGeneration != host.Generation || host.Spec.Secret.Name != r.HostSecret.Name || host.Spec.Secret.Namespace != r.HostSecret.Namespace {
			return liberr.New("registered offload Host changed")
		}
		keys = append(keys, r.HostSecret)
	case api.ESXiCloneMethodSSH:
		keys = append(keys, r.SSHPrivate, r.SSHPublic)
	}
	for _, key := range keys {
		s := &core.Secret{}
		err = offload.GetReference(ctx, c, key, s)
		if err != nil {
			return
		}
		if key == r.SSHPrivate || key == r.SSHPublic {
			owner := meta.GetControllerOf(s)
			if owner == nil || owner.Kind != "Provider" || owner.APIVersion != api.SchemeGroupVersion.String() || owner.UID != r.Source.UID || owner.Name != r.Source.Name {
				return liberr.New("registered offload SSH key owner changed")
			}
		}
	}
	return
}

func (r *Record) matchesStorage(storage *api.StorageMap) bool {
	for _, pair := range storage.Spec.Map {
		plugin := pair.OffloadPlugin
		if plugin == nil || pair.Destination.StorageClass != r.StorageClass {
			continue
		}
		vendor := api.StorageVendorProduct(r.Spec.StorageVendorProduct)
		if r.VolumeMode == core.PersistentVolumeBlock {
			cfg := plugin.VSphereXcopyPluginConfig
			if cfg != nil && cfg.SecretRef == r.ArraySecret.Name && cfg.StorageVendorProduct == vendor {
				return true
			}
		} else {
			cfg := plugin.VSphereNfsCopyPluginConfig
			if cfg != nil && cfg.SecretRef == r.ArraySecret.Name && cfg.StorageVendorProduct == vendor {
				return true
			}
		}
	}
	return false
}
