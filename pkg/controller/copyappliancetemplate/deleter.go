package copyappliancetemplate

import (
	"context"
	"errors"

	"github.com/vmware/govmomi/find"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	libvsphere "github.com/kubev2v/forklift/pkg/lib/vsphere"
)

// Deleter removes the artifacts of a template build.
type Deleter struct {
	k8sclient.Client
	Labeler
	Template *api.CopyApplianceTemplate
}

// VCenterTemplate deletes the vCenter template if it is present.
func (r *Deleter) VCenterTemplate(ctx context.Context) (err error) {
	cat := r.Template

	vc, err := connectProvider(ctx, cat.Status.Referenced.Provider, cat.Status.Referenced.ProviderSecret)
	if err != nil {
		return
	}
	defer func() { _ = vc.Close(ctx) }()
	ref, err := vc.FindVM(ctx, cat.Spec.Folder, cat.Spec.TemplateName, true)
	var missing *find.NotFoundError
	if errors.As(err, &missing) {
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	return libvsphere.Destroy(ctx, ref.VM)
}

// BuildPods deletes the pods associated with the template build.
func (r *Deleter) BuildPods(ctx context.Context) (err error) {
	cat := r.Template
	list := &core.PodList{}
	err = r.List(
		ctx,
		list,
		k8sclient.InNamespace(cat.Namespace),
		k8sclient.MatchingLabels(r.Labeler.BuildPodLabels(cat)),
	)
	if err != nil {
		return liberr.Wrap(err)
	}
	for i := range list.Items {
		err = r.Delete(ctx, &list.Items[i])
		if k8serr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return liberr.Wrap(err)
		}
	}
	return nil
}
