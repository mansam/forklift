package provider

import (
	"context"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	cat "github.com/kubev2v/forklift/pkg/controller/copyappliancetemplate"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *Reconciler) EnsureCopyApplianceTemplate(ctx context.Context, provider *api.Provider) (err error) {
	builder := cat.Builder{}
	ensurer := cat.Ensurer{Client: r.Client, Log: r.Log}
	template := builder.Template(provider)
	template, err = ensurer.Template(ctx, provider, template)
	if err != nil {
		return
	}
	return
}

func (r *Reconciler) DeleteCopyApplianceTemplate(ctx context.Context, provider *api.Provider) (err error) {
	labeler := cat.Labeler{}
	list := &api.CopyApplianceTemplateList{}
	err = r.List(ctx, list, &k8sclient.ListOptions{
		LabelSelector: k8slabels.SelectorFromSet(labeler.TemplateLabels(provider)),
		Namespace:     provider.Namespace,
	})
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	propagation := v1.DeletePropagationForeground
	for i := range list.Items {
		item := &list.Items[i]
		err = r.Delete(ctx, item, &k8sclient.DeleteOptions{PropagationPolicy: &propagation})
		if err != nil {
			if k8serrors.IsNotFound(err) {
				err = nil
				continue
			}
			err = liberr.Wrap(err)
			return
		}
	}
	return
}

// copyApplianceTemplateSync keeps a provider's copy appliance template in step with the provider's
// settings and the controller's own image settings. The template itself is
// created by the console or the API; this only maintains one that is already
// there. Built for a single reconcile pass and discarded.
//type copyApplianceTemplateSync struct {
//	client   k8sclient.Client
//	provider *api.Provider
//}
//
//func newCopyApplianceTemplateSync(client k8sclient.Client, provider *api.Provider) *copyApplianceTemplateSync {
//	return &copyApplianceTemplateSync{client: client, provider: provider}
//}
//
//// Run applies the provider's settings to its copy appliance template.
//func (s *copyApplianceTemplateSync) Run(ctx context.Context) error {
//	if !inventoryReady(s.provider) {
//		return nil
//	}
//	if Settings.BaseDiskContainerImage == "" {
//		return nil
//	}
//
//	template := &api.CopyApplianceTemplate{}
//	key := k8sclient.ObjectKey{
//		Namespace: s.provider.Namespace,
//		Name:      s.provider.CopyApplianceTemplateName(),
//	}
//	err := s.client.Get(ctx, key, template)
//	if k8serr.IsNotFound(err) {
//		// Created explicitly by the console or the API; not ours to make.
//		return nil
//	}
//	if err != nil {
//		return liberr.Wrap(err, "template", key.Name)
//	}
//
//	found := template.DeepCopy()
//	// The template request owns placement; provider reconciliation updates build settings.
//	template.Spec.Provider = core.ObjectReference{
//		Name:      s.provider.Name,
//		Namespace: s.provider.Namespace,
//	}
//	template.Spec.TemplateName = s.provider.CopyApplianceTemplateName()
//	template.Spec.BaseDisk = api.CopyApplianceTemplateBaseDisk{
//		ContainerImage: Settings.BaseDiskContainerImage,
//	}
//	template.Spec.Resources = api.CopyApplianceTemplateResources{
//		CPU:       Settings.TemplateCPUs,
//		MemoryMiB: Settings.TemplateMemoryMiB,
//	}
//	template.Spec.BuilderImage = Settings.BuilderImage
//
//	if err = k8sutil.SetControllerReference(s.provider, template, s.client.Scheme()); err != nil {
//		return liberr.Wrap(err)
//	}
//	if reflect.DeepEqual(found.Spec, template.Spec) &&
//		reflect.DeepEqual(found.OwnerReferences, template.OwnerReferences) {
//		return nil
//	}
//	// Update rather than Patch: a patch is sent even when the diff is empty,
//	// which would turn every pass into a write.
//	if err = s.client.Update(ctx, template); err != nil {
//		return liberr.Wrap(err, "template", key.Name)
//	}
//	return nil
//}
