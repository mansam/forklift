package copyappliancetemplate

import (
	"context"
	"errors"
	"fmt"
	"path"

	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	templatevsphere "github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const (
	baseDiskNotValid       = "BaseDiskNotValid"
	templateNameNotValid   = "TemplateNameNotValid"
	datastoreNotValid      = "DatastoreNotValid"
	networkNotValid        = "NetworkNotValid"
	folderNotValid         = "FolderNotValid"
	providerSecretNotValid = "ProviderSecretNotValid"
	sshSecretNotValid      = "SSHPublicKeySecretNotValid"
	placementNotReady      = "PlacementNotReady"
)

// Validate sets spec and dependency conditions and populates cat.Status.Referenced.
func (r *Reconciler) Validate(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	cat.Status.Referenced = api.CopyApplianceTemplateReferenced{}
	r.validateRequiredFields(cat)
	if cat.Status.HasBlockerCondition() {
		return
	}
	err = r.validateProvider(ctx, cat)
	if err != nil {
		return
	}
	if cat.Status.HasBlockerCondition() {
		return
	}

	err = r.validateCredentials(ctx, cat)
	if err != nil {
		return
	}
	if cat.Status.HasBlockerCondition() {
		return
	}
	err = r.validateSSHSecret(ctx, cat)
	return
}

func (r *Reconciler) validateRequiredFields(cat *api.CopyApplianceTemplate) {
	if cat.Spec.Provider.Name == "" || cat.Spec.Provider.Namespace == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "spec.provider.name and spec.provider.namespace are required.",
		})
	}
	if cat.Spec.TemplateName == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     templateNameNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "spec.templateName is required.",
		})
	}
	if cat.Spec.Datastore == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     datastoreNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "spec.datastore is required.",
		})
	}
	if cat.Spec.Network == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     networkNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "spec.network is required.",
		})
	}
	if !validFolderPath(cat.Spec.Folder) {
		cnd := libcnd.Condition{
			Type:     folderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   "NotValid",
			Message:  "spec.folder must be an absolute vSphere VM inventory path.",
		}
		if cat.Spec.Folder == "" {
			cnd.Reason = validation.NotSet
			cnd.Message = "spec.folder is required."
		}
		cat.Status.SetCondition(cnd)
	}
}

func validFolderPath(folder string) bool {
	return len(folder) > 1 && path.IsAbs(folder) && folder[1] != '/'
}

func (r *Reconciler) validateProvider(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	ref := cat.Spec.Provider
	if ref.Namespace != cat.Namespace {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   "NamespaceMismatch",
			Message:  "The copy appliance template and provider must be in the same namespace to mount the provider's private SSH secret for verification.",
		})
		return
	}
	provider := &api.Provider{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, provider)
	if k8serr.IsNotFound(err) {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotFound,
			Message:  fmt.Sprintf("Provider %s not found.", path.Join(ref.Namespace, ref.Name)),
		})
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}

	if !provider.ScopedVSphere() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.TypeNotValid,
			Message:  "`spec.provider` must reference a datacenter-scoped vSphere provider.",
		})
		return
	}

	if !provider.DeletionTimestamp.IsZero() || !provider.Status.IsReady() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotReady,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Message:  "Provider is not ready.",
		})
		return
	}

	cat.Status.Referenced.Provider = provider
	return
}

func (r *Reconciler) validateCredentials(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	ref := cat.Status.Referenced.Provider.Spec.Secret
	if ref.Name == "" || ref.Namespace == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     providerSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "The provider must reference a vCenter credentials secret.",
		})
		return
	}
	secret := &core.Secret{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, secret)
	if k8serr.IsNotFound(err) {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     providerSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotFound,
			Message:  fmt.Sprintf("vCenter credentials secret %s/%s not found.", ref.Namespace, ref.Name),
		})
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	if len(secret.Data["user"]) == 0 || len(secret.Data["password"]) == 0 {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     providerSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   "DataError",
			Message:  "The vCenter credentials secret must contain non-empty user and password entries.",
		})
		return
	}
	cat.Status.Referenced.Credentials = secret
	return
}

func (r *Reconciler) validateSSHSecret(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	provider := cat.Status.Referenced.Provider
	name := provider.Status.CopyApplianceSSHPublicSecret
	if name == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     sshSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "The provider has not published a copy appliance SSH public key secret.",
		})
		return
	}
	secret := &core.Secret{}
	err = r.Get(ctx, client.ObjectKey{Namespace: provider.Namespace, Name: name}, secret)
	if k8serr.IsNotFound(err) {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     sshSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotFound,
			Message:  fmt.Sprintf("Copy appliance SSH public key secret %s/%s not found.", provider.Namespace, name),
		})
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	key := string(secret.Data["public-key"])
	if key == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     sshSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   "DataError",
			Message:  fmt.Sprintf("Copy appliance SSH public key secret %s/%s has no public-key data.", provider.Namespace, name),
		})
		return
	}
	cat.Status.Referenced.SSHPublicKey = key
	return
}

// ValidatePlacement resolves the template placement and records inventory conditions.
func (r *Reconciler) ValidatePlacement(ctx context.Context, cat *api.CopyApplianceTemplate, vc *templatevsphere.Client) (placement templatevsphere.Placement, err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	b := PlacementBuilder{Inventory: inventory, Client: vc.Client.Client}
	placement, err = b.Build(ctx, cat.Spec)
	err = r.validateInventoryResult(cat, err)
	return
}

// ValidateDatastoreCapacity sets a condition if the datastore cannot fit a new template.
func (r *Reconciler) ValidateDatastoreCapacity(cat *api.CopyApplianceTemplate, placement templatevsphere.Placement) {
	if placement.FreeBytes < templatevsphere.DefaultTemplateDatastoreFreeBytes {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     datastoreNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   "InsufficientSpace",
			Message:  fmt.Sprintf("Datastore %q has less than 10 GiB free for template import.", cat.Spec.Datastore),
		})
	}
}

func (r *Reconciler) validateInventoryResult(cat *api.CopyApplianceTemplate, err error) error {
	var providerNotReady web.ProviderNotReadyError
	var issue placementIssue
	switch {
	case errors.As(err, &providerNotReady):
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotReady,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Message:  "Provider is not ready.",
		})
	case errors.As(err, &issue):
		cat.Status.SetCondition(libcnd.Condition{
			Type:     issue.condition,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   issue.reason,
			Message:  issue.message,
		})
	default:
		return err
	}
	return nil
}
