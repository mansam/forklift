package copyappliance

import (
	"context"
	"fmt"
	"path"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	CopyApplianceTemplateNotValid = "CopyApplianceTemplateNotValid"
	CopyApplianceTemplateNotReady = "CopyApplianceTemplateNotReady"
)

func (r *Reconciler) Validate(ctx context.Context, ca *api.CopyAppliance) (err error) {
	err = r.validateCopyApplianceTemplate(ctx, ca)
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
