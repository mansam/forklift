package copyappliancetemplate

import (
	"context"
	"errors"
	"fmt"

	"github.com/vmware/govmomi/find"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/version"
	templatevsphere "github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	libvsphere "github.com/kubev2v/forklift/pkg/lib/vsphere"
)

// PrepareDeployment resets the stage for a new generation or resumes verification of a legacy template.
func (r *Reconciler) PrepareDeployment(cat *api.CopyApplianceTemplate) {
	cat.Status.DeleteCondition(api.CopyApplianceChecked)
	if cat.Status.ObservedGeneration < cat.Generation {
		cat.Status.Stage = api.StageEnsureTemplate
		return
	}
	if cat.Status.Phase == api.CopyApplianceTemplatePhaseSucceeded || cat.Status.Stage == api.StageTemplateFinished {
		cat.Status.Stage = api.StageVerifyAppliance
	}
}

// Deploy reconciles one deployment stage using dependencies resolved by Validate.
func (r *Reconciler) Deploy(ctx context.Context, cat *api.CopyApplianceTemplate) error {
	cat.Status.Phase = api.CopyApplianceTemplatePhaseRunning
	cat.Status.CompletionTime = nil
	if cat.Namespace != cat.Status.Referenced.Provider.Namespace {
		r.fail(cat, liberr.New("Verification requires the copy appliance template and provider to be in the same namespace because the appliance mounts the provider's private secret."))
		return nil
	}

	switch cat.Status.Stage {
	case "", api.StageEnsurePrerequisites, api.StageEnsureTemplate:
		cat.Status.Stage = api.StageEnsureTemplate
		wait, err := r.CleanupCheck(ctx, cat)
		if err != nil {
			return err
		}
		if wait > 0 {
			cat.Status.Message = "Waiting for the previous check appliance to be removed."
			return nil
		}
		cat.Status.Template.DiskHash = version.DiskHash(cat.Spec, cat.Status.Referenced.SSHPublicKey)
		cat.Status.Template.ConfigHash = version.ConfigHash(cat.Spec)
		cat.Status.Template.BaseContainerImage = cat.Spec.BaseDisk.ContainerImage
		cat.Status.Message = "Ensuring template prerequisites and reuse."
		vc, err := connectProvider(ctx, cat.Status.Referenced.Provider, cat.Status.Referenced.Credentials)
		if err != nil {
			return err
		}
		defer func() { _ = vc.Close(ctx) }()
		placement, err := r.ValidatePlacement(ctx, cat, vc)
		if err != nil {
			return err
		}
		if cat.Status.HasBlockerCondition() {
			return nil
		}
		err = r.EnsureTemplate(ctx, cat, vc, placement)
		if err != nil {
			r.fail(cat, err)
		}
	case api.StageBuildAndUpload:
		err := r.BuildAndUpload(ctx, cat)
		if err != nil {
			r.fail(cat, err)
		}
	case api.StageVerifyAppliance:
		passed, err := r.Verify(ctx, cat)
		if err != nil {
			r.Log.Error(err, "Could not reconcile the check appliance.")
			cat.Status.Message = fmt.Sprintf("Could not reconcile the check appliance: %s", err)
			return nil
		}
		if !passed {
			return nil
		}
		cat.Status.Stage = api.StageTemplateFinished
		cat.Status.Phase = api.CopyApplianceTemplatePhaseSucceeded
		now := meta.Now()
		cat.Status.CompletionTime = &now
		cat.Status.Message = "Copy appliance template is ready."
		cat.Status.SetCondition(libcnd.Condition{
			Type:     libcnd.Ready,
			Status:   libcnd.True,
			Category: libcnd.Required,
			Message:  cat.Status.Message,
		})
	default:
		r.fail(cat, liberr.New("Unknown copy appliance template stage.", "stage", cat.Status.Stage))
	}
	return nil
}

// ResolvePhaseConditions marks a deployment pending when validation blocks it.
func (r *Reconciler) ResolvePhaseConditions(cat *api.CopyApplianceTemplate) {
	if !cat.Status.HasBlockerCondition() || cat.Status.HasCondition(api.CopyApplianceTemplateFailed) {
		return
	}
	cat.Status.Phase = api.CopyApplianceTemplatePhasePending
	cat.Status.CompletionTime = nil
	cat.Status.Message = "Copy appliance template validation is blocked. See status conditions."
}

// EnsureTemplate reuses a matching template or prepares its replacement.
func (r *Reconciler) EnsureTemplate(ctx context.Context, cat *api.CopyApplianceTemplate, vc *templatevsphere.Client, placement templatevsphere.Placement) (err error) {
	ref, findErr := vc.FindVM(ctx, cat.Spec.Folder, cat.Spec.TemplateName, true)
	var missing *find.NotFoundError
	if findErr != nil && !errors.As(findErr, &missing) {
		return liberr.Wrap(findErr)
	}
	if ref != nil {
		var anns map[string]string
		anns, err = vc.GetAnnotationMap(ctx, ref.VM)
		if err != nil {
			return
		}
		if anns[templatevsphere.DiskHashAnnotation] == cat.Status.Template.DiskHash &&
			anns[templatevsphere.PlacementAnnotation] == placement.DiskAndNetwork() {
			cat.Status.Template.Moref = ref.Moref
			if anns[templatevsphere.ConfigHashAnnotation] != cat.Status.Template.ConfigHash {
				err = r.reconfigureTemplate(ctx, cat, vc, placement, ref)
				if err != nil {
					return
				}
			}
			cat.Status.Message = "Reusing existing vCenter template."
			cat.Status.SetCondition(libcnd.Condition{
				Type:     api.CopyApplianceTemplateUpToDate,
				Status:   libcnd.True,
				Category: libcnd.Advisory,
				Message:  cat.Status.Message,
			})
			cat.Status.Stage = api.StageVerifyAppliance
			return
		}
	}

	r.ValidateDatastoreCapacity(cat, placement)
	if cat.Status.HasBlockerCondition() {
		return
	}
	b := Builder{Template: cat}
	e := Ensurer{Client: r.Client, Template: cat}
	d := Deleter{Client: r.Client, Template: cat}
	secret := b.CredentialsSecret(cat.Status.Referenced.Provider, cat.Status.Referenced.Credentials, placement)
	err = e.CredentialsSecret(ctx, secret)
	if err != nil {
		return
	}
	err = d.BuildPods(ctx)
	if err != nil {
		return
	}
	if ref != nil {
		task, destroyErr := ref.VM.Destroy(ctx)
		if destroyErr != nil {
			return liberr.Wrap(destroyErr)
		}
		err = liberr.Wrap(task.Wait(ctx))
		if err != nil {
			return
		}
	}
	cat.Status.Stage = api.StageBuildAndUpload
	cat.Status.Message = "Building and uploading template."
	return
}

func (r *Reconciler) reconfigureTemplate(ctx context.Context, cat *api.CopyApplianceTemplate, vc *templatevsphere.Client, placement templatevsphere.Placement, ref *libvsphere.VMRef) (err error) {
	b := Builder{Template: cat}
	err = vc.ReconfigureTemplateHardware(ctx, placement, ref.VM, b.TemplateHardware())
	if err != nil {
		return liberr.Wrap(err)
	}
	err = vc.SetAnnotationMap(ctx, ref.VM, map[string]string{
		templatevsphere.DiskHashAnnotation:           cat.Status.Template.DiskHash,
		templatevsphere.ConfigHashAnnotation:         cat.Status.Template.ConfigHash,
		templatevsphere.BaseContainerImageAnnotation: cat.Spec.BaseDisk.ContainerImage,
		templatevsphere.ImportedAtAnnotation:         cat.CreationTimestamp.UTC().Format("2006-01-02T15:04:05Z"),
	})
	if err != nil {
		return liberr.Wrap(err, "Stamp template", "name", ref.Name, "moref", ref.Moref)
	}
	return
}

// BuildAndUpload ensures the build pod and records the uploaded template when the pod succeeds.
func (r *Reconciler) BuildAndUpload(ctx context.Context, cat *api.CopyApplianceTemplate) (err error) {
	e := Ensurer{Client: r.Client, Template: cat}
	pod, err := e.Pod(ctx, cat.Status.Referenced.Provider, cat.Status.Referenced.SSHPublicKey)
	if err != nil {
		return
	}
	cat.Status.BuildPod = &core.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name}
	if pod.Status.Phase != core.PodSucceeded {
		cat.Status.Message = "Waiting for copy appliance template build pod."
		return
	}

	vc, err := connectProvider(ctx, cat.Status.Referenced.Provider, cat.Status.Referenced.Credentials)
	if err != nil {
		return
	}
	defer func() { _ = vc.Close(ctx) }()
	ref, err := vc.FindVM(ctx, cat.Spec.Folder, cat.Spec.TemplateName, true)
	if err != nil {
		return liberr.Wrap(err, "Find template after build", "name", cat.Spec.TemplateName)
	}
	now := meta.Now()
	cat.Status.Template.ImportedAt = &now
	cat.Status.Template.Moref = ref.Moref
	cat.Status.Stage = api.StageVerifyAppliance
	cat.Status.Message = "Template uploaded."
	return
}

func (r *Reconciler) fail(cat *api.CopyApplianceTemplate, err error) {
	cat.Status.Phase = api.CopyApplianceTemplatePhaseFailed
	now := meta.Now()
	cat.Status.CompletionTime = &now
	cat.Status.Message = fmt.Sprintf("The copy appliance template has failed. %s", err)
	cat.Status.SetCondition(libcnd.Condition{
		Type:     api.CopyApplianceTemplateFailed,
		Status:   libcnd.True,
		Category: libcnd.Critical,
		Message:  cat.Status.Message,
	})
}

func connectProvider(ctx context.Context, provider *api.Provider, secret *core.Secret) (*templatevsphere.Client, error) {
	gc, err := libvsphere.ConnectProvider(
		ctx,
		provider.Spec.URL,
		string(secret.Data["user"]),
		string(secret.Data["password"]),
		provider.Status.Fingerprint,
		secret,
	)
	if err != nil {
		return nil, err
	}
	return templatevsphere.NewClient(gc)
}
