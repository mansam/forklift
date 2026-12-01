package copyappliancetemplate

import (
	"context"
	"errors"
	"time"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	core "k8s.io/api/core/v1"
)

// Stages
const (
	StageCreateBuildPod       = "CreateBuildPod"
	StageWaitForTemplate      = "WaitForTemplate"
	StageCreateCheckAppliance = "CreateCheckAppliance"
	StageComplete             = "Complete"
)

func (r *Reconciler) WaitForTemplate(cat *api.CopyApplianceTemplate) (id string, found bool, err error) {
	inventory, err := web.NewClient(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	templateRef := &ref.Ref{
		Name: cat.Spec.TemplateName,
		Type: "template",
	}
	_, err = inventory.VM(templateRef)
	if err != nil {
		if errors.As(err, &web.NotFoundError{}) {
			err = nil
			return
		}
		return
	}
	id = templateRef.ID
	found = true
	return
}

func (r *Reconciler) Deploy(ctx context.Context, cat *api.CopyApplianceTemplate) (reQ time.Duration, err error) {
	build := Builder{
		CopyApplianceTemplate: cat,
	}
	ensure := Ensurer{
		Client:                r.Client,
		CopyApplianceTemplate: cat,
		Log:                   r.Log,
	}
	switch cat.Status.Stage {
	case "", StageCreateBuildPod:
		sshKeys, kErr := NewSSHKeyPair()
		if kErr != nil {
			err = kErr
			return
		}
		selfSignedCA, kErr := NewSelfSignedCA(ForkliftCASubjectName)
		if kErr != nil {
			err = kErr
			return
		}
		templateSecret := build.TemplateSecret(sshKeys, selfSignedCA)
		templateSecret, err = ensure.Secret(ctx, templateSecret)
		if err != nil {
			return
		}
		buildPodSecret := build.BuildPodSecret(templateSecret)
		buildPodSecret, err = ensure.Secret(ctx, buildPodSecret)
		if err != nil {
			return
		}
		pod := build.BuildPod(buildPodSecret)
		pod, err = ensure.BuildPod(ctx, pod)
		if err != nil {
			return
		}
		switch pod.Status.Phase {
		case core.PodSucceeded:
			cat.Status.Stage = StageWaitForTemplate
			reQ = base.FastReQ
		case core.PodFailed:
			cat.Status.Stage = StageComplete
			cat.Status.Phase = api.CopyApplianceTemplatePhaseFailed
			cat.Status.SetCondition(libcnd.Condition{
				Type:     api.CopyApplianceTemplateFailed,
				Status:   libcnd.True,
				Category: libcnd.Critical,
				Reason:   api.CopyApplianceTemplateBuildPodFailed,
			})
		}
	case StageWaitForTemplate:
		id, ready, wErr := r.WaitForTemplate(cat)
		if wErr != nil {
			err = wErr
			return
		}
		if !ready {
			reQ = base.SlowReQ
			return
		}
		cat.Status.Template.Moref = id
		cat.Status.Stage = StageCreateCheckAppliance
		reQ = base.FastReQ
	case StageCreateCheckAppliance:
		appliance := build.CheckAppliance()
		appliance, err = ensure.CheckAppliance(ctx, appliance)
		if err != nil {
			return
		}
		if appliance.Status.IsReady() {
			cat.Status.Stage = StageComplete
			cat.Status.SetCondition(libcnd.Condition{
				Type:     libcnd.Ready,
				Status:   libcnd.True,
				Category: libcnd.Advisory,
				Reason:   api.CopyApplianceCheckPassed,
			})
		} else if appliance.Status.Phase == api.PhaseDeployFailed {
			cat.Status.Stage = StageComplete
			cat.Status.SetCondition(libcnd.Condition{
				Type:     api.CopyApplianceTemplateFailed,
				Status:   libcnd.True,
				Category: libcnd.Critical,
				Reason:   api.CopyApplianceCheckFailed,
			})
		}
		return
	case StageComplete:
	default:
	}
	return
}
