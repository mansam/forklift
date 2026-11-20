package copyappliancetemplate

import (
	"context"
	"time"

	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/controller/copyappliance"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const checkInputAnnotation = "forklift.konveyor.io/check-input"

type probeManager struct {
	client.Client
	reader   client.Reader
	template *api.CopyApplianceTemplate
}

func (r *Reconciler) probes(cat *api.CopyApplianceTemplate) *probeManager {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	return &probeManager{Client: r.Client, reader: reader, template: cat}
}

func (r *probeManager) createCheck(ctx context.Context, verificationDigest string) (err error) {
	cat := r.template
	b, err := copyappliance.NewBuilder(cat.Status.Referenced.Provider)
	if err != nil {
		return
	}
	probe, err := b.Check(cat)
	if err != nil {
		return
	}
	probe.Annotations = map[string]string{checkInputAnnotation: verificationDigest}
	err = controllerutil.SetControllerReference(cat, probe, r.Scheme())
	if err != nil {
		return liberr.Wrap(err)
	}
	return liberr.Wrap(r.Create(ctx, probe))
}

func (r *probeManager) listChecks(ctx context.Context) (probes []*api.CopyAppliance, err error) {
	cat := r.template
	list := &api.CopyApplianceList{}
	// An uncached list includes probes created immediately before CAT deletion.
	err = r.reader.List(ctx, list, client.InNamespace(cat.Namespace), client.MatchingLabels{
		api.LabelSubapp:                   api.SubappCheck,
		api.LabelCopyApplianceTemplateUID: string(cat.UID),
	})
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	for i := range list.Items {
		probe := &list.Items[i]
		owner := meta.GetControllerOfNoCopy(probe)
		if owner == nil || owner.UID != cat.UID || owner.Name != cat.Name ||
			owner.Kind != "CopyApplianceTemplate" || owner.APIVersion != api.SchemeGroupVersion.String() ||
			probe.Labels[api.LabelMigration] != "" || len(probe.Spec.AttachDisks) != 0 {
			continue
		}
		probes = append(probes, probe)
	}
	return
}

// CleanupCheck requests deletion of owned checks. A positive delay means at least
// one check was present; poll until all checks have finalized before proceeding.
func (r *probeManager) CleanupCheck(ctx context.Context) (wait time.Duration, err error) {
	probes, err := r.listChecks(ctx)
	if err != nil || len(probes) == 0 {
		return
	}
	wait = base.SlowReQ
	err = r.deleteChecks(ctx, probes...)
	return
}

func (r *probeManager) deleteChecks(ctx context.Context, probes ...*api.CopyAppliance) (err error) {
	for _, probe := range probes {
		if !probe.DeletionTimestamp.IsZero() {
			continue
		}
		err = r.Delete(ctx, probe, client.Preconditions{UID: &probe.UID})
		if k8serr.IsNotFound(err) {
			err = nil
		}
		if err != nil {
			return liberr.Wrap(err)
		}
	}
	return
}
