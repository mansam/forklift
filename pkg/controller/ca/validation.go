package ca

import (
	"context"
	"errors"
	"fmt"
	"path"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/copyappliancetemplate"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	inv "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	ResourcePoolNotValid          = "ResourcePoolNotValid"
	HostNotValid                  = "HostNotValid"
	DatastoreNotValid             = "DatastoreNotValid"
	FolderNotValid                = "FolderNotValid"
	CopyApplianceTemplateNotValid = "CopyApplianceTemplateNotValid"
	CopyApplianceTemplateNotReady = "CopyApplianceTemplateNotReady"
	VirtualMachineNotValid        = "VirtualMachineNotValid"
	Ambiguous                     = "Ambiguous"
)

func (r *Reconciler) Validate(ctx context.Context, ca *api.CopyAppliance) (err error) {
	err = r.validateCopyApplianceTemplate(ctx, ca)
	if err != nil {
		return
	}
	if ca.Status.HasBlockerCondition() {
		return
	}
	err = r.validateProvider(ctx, ca)
	if err != nil {
		return
	}
	if ca.Status.HasBlockerCondition() {
		return
	}
	err = r.validateVirtualMachine(ca)
	if err != nil {
		return
	}
	err = r.validateDatastore(ca)
	if err != nil {
		return
	}
	err = r.validateHost(ca)
	if err != nil {
		return
	}
	err = r.validateFolder(ca)
	if err != nil {
		return
	}
	err = r.validateResourcePool(ca)
	if err != nil {
		return
	}
	return
}

func (r *Reconciler) validateCopyApplianceTemplate(ctx context.Context, ca *api.CopyAppliance) (err error) {
	ref := ca.Spec.CopyApplianceTemplate
	cat := &api.CopyApplianceTemplate{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, cat)
	if err != nil {
		if k8serr.IsNotFound(err) {
			cat.Status.SetCondition(libcnd.Condition{
				Type:     CopyApplianceTemplateNotValid,
				Status:   libcnd.True,
				Category: libcnd.Critical,
				Reason:   validation.NotFound,
				Message:  fmt.Sprintf("CopyApplianceTemplate `%s` not found.", path.Join(ref.Namespace, ref.Name)),
			})
			err = nil
			return
		}
		err = liberr.Wrap(err)
		return err
	}
	if ca.Spec.VM.NotSet() && cat.Status.Stage == copyappliancetemplate.StageWaitForTemplate {
		return
	}
	if !cat.DeletionTimestamp.IsZero() || !cat.Status.IsReady() {
		cat.Status.SetCondition(libcnd.Condition{
			Type:     CopyApplianceTemplateNotReady,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Message:  "CopyApplianceTemplate is not ready.",
		})
		return
	}
	ca.Status.Referenced.CopyApplianceTemplate = cat
	return
}

func (r *Reconciler) validateProvider(ctx context.Context, ca *api.CopyAppliance) (err error) {
	ref := ca.Status.Referenced.CopyApplianceTemplate.Spec.Provider
	provider := &api.Provider{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, provider)
	if k8serr.IsNotFound(err) {
		ca.Status.SetCondition(libcnd.Condition{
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
		ca.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotValid,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Reason:   validation.TypeNotValid,
			Message:  "`spec.provider` must reference a datacenter-scoped vSphere provider.",
		})
		return
	}

	if !provider.DeletionTimestamp.IsZero() || !provider.Status.IsReady() {
		ca.Status.SetCondition(libcnd.Condition{
			Type:     validation.ProviderNotReady,
			Status:   libcnd.True,
			Category: libcnd.Critical,
			Message:  "Provider is not ready.",
		})
		return
	}

	ca.Status.Referenced.Provider = provider
	return
}

func (r *Reconciler) validateVirtualMachine(ca *api.CopyAppliance) (err error) {
	ref := ca.Spec.VM
	if ref.NotSet() {
		// probably a check appliance.
		return
	}
	inventory, err := web.NewClient(ca.Status.Referenced.Provider)
	if err != nil {
		return
	}
	_, iErr := inventory.VM(&ref)
	if iErr != nil {
		if errors.As(iErr, &web.NotFoundError{}) {
			ca.Status.SetCondition(libcnd.Condition{
				Type:     VirtualMachineNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "VirtualMachine not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			ca.Status.SetCondition(libcnd.Condition{
				Type:     VirtualMachineNotValid,
				Status:   libcnd.True,
				Reason:   Ambiguous,
				Category: libcnd.Critical,
				Message:  "VirtualMachine has ambiguous ref.",
			})
			return
		}
		err = iErr
		return
	}
	ca.Status.Referenced.VM = ref
	return
}

func (r *Reconciler) validateDatastore(ca *api.CopyAppliance) (err error) {
	inventory, err := web.NewClient(ca.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := ca.Spec.Datastore
	if ref.NotSet() {
		ca.Status.SetCondition(libcnd.Condition{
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
			ca.Status.SetCondition(libcnd.Condition{
				Type:     DatastoreNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Datastore not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			ca.Status.SetCondition(libcnd.Condition{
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
	ca.Status.Referenced.Datastore = ref
	return
}

func (r *Reconciler) validateFolder(ca *api.CopyAppliance) (err error) {
	inventory, err := web.NewClient(ca.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := ca.Spec.Folder
	if ref.NotSet() {
		ca.Status.SetCondition(libcnd.Condition{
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
			ca.Status.SetCondition(libcnd.Condition{
				Type:     FolderNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Folder not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			ca.Status.SetCondition(libcnd.Condition{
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
	ca.Status.Referenced.Folder = ref
	return
}

func (r *Reconciler) validateHost(ca *api.CopyAppliance) (err error) {
	inventory, err := web.NewClient(ca.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := ca.Spec.Host
	if ref.NotSet() {
		ca.Status.SetCondition(libcnd.Condition{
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
			ca.Status.SetCondition(libcnd.Condition{
				Type:     HostNotValid,
				Status:   libcnd.True,
				Reason:   validation.NotFound,
				Category: libcnd.Critical,
				Message:  "Host not found.",
			})
			return
		}
		if errors.As(iErr, &web.RefNotUniqueError{}) {
			ca.Status.SetCondition(libcnd.Condition{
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
	ca.Status.Referenced.Host = ref
	return
}

func (r *Reconciler) validateResourcePool(ca *api.CopyAppliance) (err error) {
	inventory, err := web.NewClient(ca.Status.Referenced.Provider)
	if err != nil {
		return
	}
	ref := ca.Spec.ResourcePool
	if ref.ID == "" {
		ca.Status.SetCondition(libcnd.Condition{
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
			ca.Status.SetCondition(libcnd.Condition{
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
	ca.Status.Referenced.ResourcePool = ref
	return
}
