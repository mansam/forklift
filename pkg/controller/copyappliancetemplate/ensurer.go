package copyappliancetemplate

import (
	"context"

	k8snet "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/kubev2v/forklift/pkg/lib/logging"
	core "k8s.io/api/core/v1"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// Ensurer creates or updates Kubernetes resources for a template build.
type Ensurer struct {
	k8sclient.Client
	CopyApplianceTemplate *api.CopyApplianceTemplate
	Log                   logging.LevelLogger
}

func (r *Ensurer) Template(ctx context.Context, provider *api.Provider, template *api.CopyApplianceTemplate) (out *api.CopyApplianceTemplate, err error) {
	list := &api.CopyApplianceTemplateList{}
	err = r.List(ctx, list, k8sclient.InNamespace(template.Namespace), k8sclient.MatchingLabels(template.Labels))
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	existing := []api.CopyApplianceTemplate{}
	for i := range list.Items {
		if list.Items[i].GetDeletionTimestamp() != nil {
			continue
		}
		existing = append(existing, list.Items[i])
	}
	if len(existing) == 0 {
		err = controllerutil.SetControllerReference(provider, template, r.Scheme())
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		err = r.Create(ctx, template)
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		r.Log.Info("Created CopyApplianceTemplate.", "copyappliancetemplate", template.Name, "namespace", template.Namespace)
		out = template
	} else {
		out = &existing[0]
	}

	return
}

// CheckAppliance ensures that the CAT's check appliance exists.
func (r *Ensurer) CheckAppliance(ctx context.Context, appliance *api.CopyAppliance) (out *api.CopyAppliance, err error) {
	list := &api.CopyApplianceList{}
	err = r.List(ctx, list, k8sclient.InNamespace(appliance.Namespace), k8sclient.MatchingLabels(appliance.Labels))
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	existing := []api.CopyAppliance{}
	for i := range list.Items {
		if list.Items[i].GetDeletionTimestamp() != nil {
			continue
		}
		existing = append(existing, list.Items[i])
	}
	if len(existing) == 0 {
		err = controllerutil.SetControllerReference(r.CopyApplianceTemplate, appliance, r.Scheme())
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		err = r.Create(ctx, appliance)
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		r.Log.Info("Created check CopyAppliance.", "copyappliance", appliance.Name, "namespace", appliance.Namespace)
		out = appliance
	} else {
		out = &existing[0]
	}

	return
}

// Secret ensures that the secret exists.
func (r *Ensurer) Secret(ctx context.Context, secret *core.Secret) (out *core.Secret, err error) {
	list := &core.SecretList{}
	err = r.List(ctx, list, k8sclient.InNamespace(secret.Namespace), k8sclient.MatchingLabels(secret.Labels))
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	existing := []core.Secret{}
	for i := range list.Items {
		if list.Items[i].GetDeletionTimestamp() != nil {
			continue
		}
		existing = append(existing, list.Items[i])
	}

	if len(existing) == 0 {
		err = controllerutil.SetControllerReference(r.CopyApplianceTemplate, secret, r.Scheme())
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		err = r.Create(ctx, secret)
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		r.Log.Info("Created secret.", "secret", secret.Name, "namespace", secret.Namespace)
		out = secret
	} else {
		out = &existing[0]
	}

	return
}

// BuildPod ensures that the CAT's build pod exists.
func (r *Ensurer) BuildPod(ctx context.Context, pod *core.Pod) (out *core.Pod, err error) {
	list := &core.PodList{}
	err = r.List(ctx, list, k8sclient.InNamespace(pod.Namespace), k8sclient.MatchingLabels(pod.Labels))
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	existing := []core.Pod{}
	for i := range list.Items {
		if list.Items[i].GetDeletionTimestamp() != nil {
			continue
		}
		existing = append(existing, list.Items[i])
	}

	if len(existing) == 0 {
		err = controllerutil.SetControllerReference(r.CopyApplianceTemplate, pod, r.Scheme())
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		err = r.SetTransferNetworkAnnotations(ctx, pod)
		if err != nil {
			r.Log.Error(err, "Failed to set transfer network annotation on build pod.", "pod", pod.Name)
			return
		}
		err = r.Create(ctx, pod)
		if err != nil {
			err = liberr.Wrap(err)
			return
		}
		r.Log.Info("Created build pod.", "pod", pod.Name, "namespace", pod.Namespace)
		out = pod
	} else {
		out = &existing[0]
	}

	return
}

// SetTransferNetworkAnnotations sets the network routing annotation on the build pod.
func (r *Ensurer) SetTransferNetworkAnnotations(ctx context.Context, pod *core.Pod) (err error) {
	network := r.CopyApplianceTemplate.Spec.TransferNetwork
	if network == nil {
		return
	}

	namespace := network.Namespace
	if namespace == "" {
		namespace = r.CopyApplianceTemplate.Namespace
	}

	nad := &k8snet.NetworkAttachmentDefinition{}
	err = r.Get(ctx, k8sclient.ObjectKey{Namespace: namespace, Name: network.Name}, nad)
	if err != nil {
		err = liberr.Wrap(err, "nad", network.Name, "namespace", namespace)
		return
	}

	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	err = base.ApplyTransferNetworkAnnotations(nad, pod.Annotations)
	if err != nil {
		return
	}

	return
}
