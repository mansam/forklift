package copyappliancetemplate

import (
	"context"
	"errors"
	"fmt"
	"path"

	vspheremodel "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	inv "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	"github.com/vmware/govmomi/vim25/types"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const (
	ResourcePoolNotValid = "ResourcePoolNotValid"
	HostNotValid         = "HostNotValid"

	baseDiskNotValid       = "BaseDiskNotValid"
	templateNameNotValid   = "TemplateNameNotValid"
	DatastoreNotValid      = "DatastoreNotValid"
	NetworkNotValid        = "NetworkNotValid"
	FolderNotValid         = "FolderNotValid"
	providerSecretNotValid = "ProviderSecretNotValid"
	sshSecretNotValid      = "SSHPublicKeySecretNotValid"
	placementNotReady      = "PlacementNotReady"
	Ambiguous              = "Ambiguous"
)

// Validate sets spec and dependency conditions and populates cat.Status.Referenced.
func (r *Reconciler) Validate(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	err = r.validateProvider(ctx, cat)
	if err != nil {
		return
	}
	if cat.Status.HasBlockerCondition() {
		return
	}
	err = r.validateProviderSecret(ctx, cat)
	if err != nil {
		return
	}
	if cat.Status.HasBlockerCondition() {
		return
	}
	err = r.validateDatastore(cat)
	if err != nil {
		return
	}
	err = r.validateNetwork(cat)
	if err != nil {
		return
	}
	err = r.validateFolder(cat)
	if err != nil {
		return
	}
	err = r.validateHost(cat)
	if err != nil {
		return
	}
	err = r.validateResourcePool(cat)
	if err != nil {
		return
	}
	return
}

// FIXME(slucidi@redhat.com): do this via CRD validation...
//func (r *Reconciler) validateRequiredFields(cat *api.CopyApplianceTemplate) {
//
//	if cat.Spec.TemplateName == "" {
//		cat.Status.SetCondition(libcnd.Condition{
//			Type:     templateNameNotValid,
//			Status:   libcnd.True,
//			Category: libcnd.Critical,
//			Reason:   validation.NotSet,
//			Message:  "spec.templateName is required.",
//		})
//	}
//}

func (r *Reconciler) validateProvider(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	ref := cat.Spec.Provider
	if cat.Spec.Provider.Name == "" || cat.Spec.Provider.Namespace == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "spec.provider.name and spec.provider.namespace are required.",
		})
		return
	}
	// TODO(slucidi@redhat.com: just make the provider a localreference
	if ref.Namespace != cat.Namespace {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   "NamespaceMismatch",
			Message:  "The copy appliance template and provider must be in the same namespace.",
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
			Message:  fmt.Sprintf("Provider `%s` not found.", path.Join(ref.Namespace, ref.Name)),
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

func (r *Reconciler) validateProviderSecret(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	ref := cat.Status.Referenced.Provider.Spec.Secret
	secret := &core.Secret{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, secret)
	if k8serr.IsNotFound(err) {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     providerSecretNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotFound,
			Message:  fmt.Sprintf("Provider secret %s/%s not found.", ref.Namespace, ref.Name),
		})
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	cat.Status.Referenced.ProviderSecret = secret
	return
}

func (r *Reconciler) validateNetwork(cat *api.CopyApplianceTemplate) (err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := cat.Spec.Network
	if ref.NotSet() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     NetworkNotValid,
			Status:   libcnd.True,
			Reason:   validation.NotSet,
			Category: libcnd.Critical,
			Message:  "Network: either `ID` or `Name` required.",
		})
		return
	}
	_, iErr := inventory.Network(&ref)
	if iErr != nil {
		if errors.As(iErr, &web.NotFoundError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     NetworkNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Network not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     NetworkNotValid,
				Status:   libcnd.True,
				Reason:   Ambiguous,
				Category: libcnd.Critical,
				Message:  "Network has ambiguous ref.",
			})
			return
		}
		err = iErr
		return
	}
	switch ref.Type {
	case vspheremodel.NetStandard:
		ref.Type = string(types.ManagedObjectTypesNetwork)
	case vspheremodel.NetDvPortGroup:
		ref.Type = string(types.ManagedObjectTypesDistributedVirtualPortgroup)
	case vspheremodel.OpaqueNetwork:
		ref.Type = string(types.ManagedObjectTypesOpaqueNetwork)
	default:
		cat.Status.SetCondition(libcnd.Condition{
			Type:     NetworkNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.TypeNotValid,
			Message: fmt.Sprintf("Network %q (%s) has variant %q and cannot be assigned to a VM.",
				ref.Name, ref.ID, ref.Type),
		})
		return
	}
	cat.Status.Referenced.Network = ref
	return
}

func (r *Reconciler) validateDatastore(cat *api.CopyApplianceTemplate) (err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := cat.Spec.Datastore
	if ref.NotSet() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     DatastoreNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.NotSet,
			Message:  "Datastore: either `ID` or `Name` required.",
		})
		return
	}
	_, iErr := inventory.Storage(&ref)
	if iErr != nil {
		if errors.As(iErr, &web.NotFoundError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     DatastoreNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Datastore not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     DatastoreNotValid,
				Status:   libcnd.True,
				Reason:   Ambiguous,
				Category: libcnd.Critical,
				Message:  "Datastore has ambiguous ref.",
			})
			return
		}
		err = iErr
		return
	}
	cat.Status.Referenced.Datastore = ref
	return
}

func (r *Reconciler) validateFolder(cat *api.CopyApplianceTemplate) (err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := cat.Spec.Folder
	if ref.NotSet() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     FolderNotValid,
			Status:   libcnd.True,
			Reason:   validation.NotSet,
			Category: libcnd.Critical,
			Message:  "Folder: either `ID` or `Name` required.",
		})
		return
	}
	_, iErr := inventory.Folder(&ref)
	if iErr != nil {
		if errors.As(iErr, &web.NotFoundError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     FolderNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Folder not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     FolderNotValid,
				Status:   libcnd.True,
				Reason:   Ambiguous,
				Category: libcnd.Critical,
				Message:  "Folder has ambiguous ref.",
			})
			return
		}
		err = iErr
		return
	}
	cat.Status.Referenced.Folder = ref
	return
}

func (r *Reconciler) validateHost(cat *api.CopyApplianceTemplate) (err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := cat.Spec.Host
	if ref.NotSet() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     HostNotValid,
			Status:   libcnd.True,
			Reason:   validation.NotSet,
			Category: libcnd.Critical,
			Message:  "Host: either `ID` or `Name` required.",
		})
		return
	}
	_, iErr := inventory.Host(&ref)
	if iErr != nil {
		if errors.As(iErr, &web.NotFoundError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     HostNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Host not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     HostNotValid,
				Status:   libcnd.True,
				Reason:   Ambiguous,
				Category: libcnd.Critical,
				Message:  "Host has ambiguous ref.",
			})
			return
		}
		err = iErr
		return
	}
	cat.Status.Referenced.Host = ref
	return
}

func (r *Reconciler) validateResourcePool(cat *api.CopyApplianceTemplate) (err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := cat.Spec.ResourcePool
	if ref.ID == "" {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     ResourcePoolNotValid,
			Status:   libcnd.True,
			Reason:   validation.NotSet,
			Category: libcnd.Critical,
			Message:  "ResourcePool: `ID` required.",
		})
		return
	}
	var pool inv.ResourcePool
	iErr := inventory.Get(&pool, ref.ID)
	if iErr != nil {
		if errors.As(iErr, &web.NotFoundError{}) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     ResourcePoolNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "ResourcePool not found.",
			})
			return
		}
		err = iErr
		return
	}
	ref.Name = pool.Name
	cat.Status.Referenced.ResourcePool = ref
	return
}
