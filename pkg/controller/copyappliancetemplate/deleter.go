package copyappliancetemplate

import (
	"context"
	"errors"
	"time"

	"github.com/vmware/govmomi/find"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	libvsphere "github.com/kubev2v/forklift/pkg/lib/vsphere"
)

// Deleter removes the artifacts of a template build.
type Deleter struct {
	client.Client
	Template *api.CopyApplianceTemplate
}

// Teardown waits for the check appliance before deleting the template and its build pods.
func (r *Reconciler) Teardown(ctx context.Context, cat *api.CopyApplianceTemplate) (time.Duration, error) {
	wait, err := r.CleanupCheck(ctx, cat)
	if err != nil || wait > 0 {
		return wait, err
	}
	d := Deleter{Client: r.Client, Template: cat}
	err = d.VCenterTemplate(ctx)
	if err != nil {
		// A vCenter cleanup failure does not block deletion of the Kubernetes resources.
		r.Log.Error(err, "Could not delete vCenter template.", "template", cat.Spec.TemplateName)
	}
	err = d.BuildPods(ctx)
	if err != nil {
		return 0, err
	}
	return 0, r.RemoveFinalizer(ctx, cat)
}

// VCenterTemplate deletes the vCenter template if it is present.
func (r *Deleter) VCenterTemplate(ctx context.Context) (err error) {
	cat := r.Template
	if cat.Spec.TemplateName == "" || cat.Spec.Folder == "" {
		return
	}
	// Cross-namespace deployments are rejected before creating any build artifacts.
	if cat.Namespace != cat.Spec.Provider.Namespace && cat.Status.Template.Moref == "" && cat.Status.BuildPod == nil {
		return
	}
	provider := &api.Provider{}
	err = r.Get(ctx, client.ObjectKey{Namespace: cat.Spec.Provider.Namespace, Name: cat.Spec.Provider.Name}, provider)
	if k8serr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	secret := &core.Secret{}
	err = r.Get(ctx, client.ObjectKey{Namespace: provider.Spec.Secret.Namespace, Name: provider.Spec.Secret.Name}, secret)
	if k8serr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	vc, err := connectProvider(ctx, provider, secret)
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
	err = r.List(ctx, list, &client.ListOptions{
		Namespace:     cat.Namespace,
		LabelSelector: k8slabels.SelectorFromSet(map[string]string{api.LabelCopyApplianceTemplate: cat.Name}),
	})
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
