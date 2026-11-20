package copyappliancetemplate

import (
	"context"

	k8snet "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// Ensurer creates or updates Kubernetes resources for a template build.
type Ensurer struct {
	client.Client
	Template *api.CopyApplianceTemplate
}

// CredentialsSecret creates or updates the build pod's credentials secret.
func (r *Ensurer) CredentialsSecret(ctx context.Context, desired *core.Secret) (err error) {
	secret := &core.Secret{}
	err = r.Get(ctx, client.ObjectKeyFromObject(desired), secret)
	if k8serr.IsNotFound(err) {
		err = controllerutil.SetControllerReference(r.Template, desired, r.Scheme())
		if err != nil {
			return liberr.Wrap(err)
		}
		return liberr.Wrap(r.Create(ctx, desired))
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	secret.StringData = desired.StringData
	err = controllerutil.SetControllerReference(r.Template, secret, r.Scheme())
	if err != nil {
		return liberr.Wrap(err)
	}
	return liberr.Wrap(r.Update(ctx, secret))
}

// Pod returns an existing build pod or creates one with the provider's public key.
func (r *Ensurer) Pod(ctx context.Context, provider *api.Provider, publicKey string) (pod *core.Pod, err error) {
	cat := r.Template
	list := &core.PodList{}
	err = r.List(ctx, list, &client.ListOptions{
		Namespace:     cat.Namespace,
		LabelSelector: k8slabels.SelectorFromSet(map[string]string{api.LabelCopyApplianceTemplate: cat.Name}),
	})
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	for i := range list.Items {
		pod := &list.Items[i]
		switch pod.Status.Phase {
		case core.PodFailed:
			err = r.Delete(ctx, pod)
			if err != nil && !k8serr.IsNotFound(err) {
				return nil, liberr.Wrap(err)
			}
		case core.PodPending, core.PodRunning, core.PodSucceeded:
			if cat.UID != "" && !meta.IsControlledBy(pod, cat) {
				err = controllerutil.SetControllerReference(cat, pod, r.Scheme())
				if err != nil {
					return nil, liberr.Wrap(err)
				}
				err = r.Update(ctx, pod)
				if err != nil {
					return nil, liberr.Wrap(err)
				}
			}
			return pod, nil
		}
	}

	ssh := provider.Status.CopyApplianceSSHPublicSecret
	if cat.Namespace != provider.Namespace {
		err = r.ensureSSHPublicSecret(ctx, ssh, publicKey)
		if err != nil {
			return
		}
	}
	annotations, err := r.transferNetworkAnnotations(ctx)
	if err != nil {
		return
	}
	b := Builder{Template: cat}
	pod = b.Pod(ssh, annotations)
	err = controllerutil.SetControllerReference(cat, pod, r.Scheme())
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	err = r.Create(ctx, pod)
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	return
}

func (r *Ensurer) transferNetworkAnnotations(ctx context.Context) (annotations map[string]string, err error) {
	cat := r.Template
	ref := cat.Spec.TransferNetwork
	if ref == nil {
		return
	}
	ns := ref.Namespace
	if ns == "" {
		ns = cat.Namespace
	}
	nad := &k8snet.NetworkAttachmentDefinition{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, nad)
	if err != nil {
		return nil, liberr.Wrap(err, "transferNetwork", ref.Name, "namespace", ns)
	}
	annotations = map[string]string{}
	err = base.ApplyTransferNetworkAnnotations(nad, annotations)
	return
}

// ensureSSHPublicSecret copies the public key into the build namespace because pods can only mount secrets in their namespace.
func (r *Ensurer) ensureSSHPublicSecret(ctx context.Context, name, key string) (err error) {
	cat := r.Template
	secret := &core.Secret{}
	err = r.Get(ctx, client.ObjectKey{Namespace: cat.Namespace, Name: name}, secret)
	if k8serr.IsNotFound(err) {
		secret = &core.Secret{
			ObjectMeta: meta.ObjectMeta{Name: name, Namespace: cat.Namespace},
			Type:       core.SecretTypeOpaque,
			Data:       map[string][]byte{"public-key": []byte(key)},
		}
		err = controllerutil.SetControllerReference(cat, secret, r.Scheme())
		if err != nil {
			return liberr.Wrap(err)
		}
		return liberr.Wrap(r.Create(ctx, secret))
	}
	if err != nil {
		return liberr.Wrap(err)
	}
	secret.Data = map[string][]byte{"public-key": []byte(key)}
	err = controllerutil.SetControllerReference(cat, secret, r.Scheme())
	if err != nil {
		return liberr.Wrap(err)
	}
	return liberr.Wrap(r.Update(ctx, secret))
}
