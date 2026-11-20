package copyappliancetemplate

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"time"

	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/controller/copyappliance"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const (
	checkDeadline        = 30 * time.Minute
	checkInputAnnotation = "forklift.konveyor.io/check-input"
	checkCondition       = "CopyApplianceChecked"
	checkPassed          = "CopyApplianceCheckPassed"
	checkFailed          = "CopyApplianceCheckFailed"
)

// Verify creates or observes the diskless check for the current template artifact.
func (r *Reconciler) Verify(ctx context.Context, cat *api.CopyApplianceTemplate) (bool, error) {
	if cat.Status.Template.Moref == "" {
		r.fail(cat, liberr.New("Cannot verify a template without a vSphere managed object reference."))
		return false, nil
	}
	input := checkInput(cat)
	fingerprint := probeFingerprint(cat, input)
	probe, err := r.GetCheck(ctx, cat)
	if err != nil {
		return false, err
	}
	switch {
	case probe == nil:
		cat.Status.Message = "Starting copy appliance verification."
		return false, r.CreateCheck(ctx, cat, fingerprint)
	case !probe.DeletionTimestamp.IsZero():
		cat.Status.Message = "Waiting for the previous check appliance to be removed."
		return false, nil
	case probe.Annotations[checkInputAnnotation] != fingerprint:
		cat.Status.Message = "Removing the check appliance for outdated inputs."
		return false, r.DeleteCheck(ctx, probe)
	}

	var failure string
	switch {
	// A diskless deployment can finish in Released without attaching disks.
	case copyappliance.IsDeployReady(probe), probe.Status.Phase == api.PhaseReleased && probe.Status.IsReady():
	case probe.Status.Phase == api.PhaseDeployFailed:
		failure = copyappliance.FailureReason(probe)
	case time.Since(probe.CreationTimestamp.Time) > checkDeadline:
		failure = fmt.Sprintf("the appliance did not come up within %s", checkDeadline)
	default:
		cat.Status.Message = fmt.Sprintf("Copy appliance verification is running (%s).", probe.Status.Phase)
		return false, nil
	}
	reason := checkPassed
	message := "Copy appliance verification passed."
	if failure != "" {
		reason = checkFailed
		message = fmt.Sprintf("Copy appliance verification failed: %s.", failure)
		r.fail(cat, liberr.New(message))
	}
	cat.Status.SetCondition(libcnd.Condition{
		Type: checkCondition, Status: libcnd.True, Category: libcnd.Advisory,
		Reason: reason, Message: message, Durable: true, Items: []string{input},
	})
	return reason == checkPassed, nil
}

// CreateCheck creates a CAT-owned appliance with the fingerprint of the tested artifact.
func (r *Reconciler) CreateCheck(ctx context.Context, cat *api.CopyApplianceTemplate, input string) error {
	b, err := copyappliance.NewBuilder(cat.Status.Referenced.Provider)
	if err != nil {
		return err
	}
	probe, err := b.Check(cat)
	if err != nil {
		return err
	}
	probe.Annotations = map[string]string{checkInputAnnotation: input}
	err = controllerutil.SetControllerReference(cat, probe, r.Client.Scheme())
	if err != nil {
		return liberr.Wrap(err)
	}
	return liberr.Wrap(r.Create(ctx, probe))
}

// GetCheck returns only the diskless check controlled by this template instance.
func (r *Reconciler) GetCheck(ctx context.Context, cat *api.CopyApplianceTemplate) (*api.CopyAppliance, error) {
	// An uncached read includes probes created just before CAT deletion.
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	probe := &api.CopyAppliance{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: cat.Namespace, Name: copyappliance.CheckName(cat)}, probe)
	if k8serr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	owner := meta.GetControllerOfNoCopy(probe)
	if owner == nil || owner.UID != cat.UID || owner.Name != cat.Name ||
		owner.Kind != "CopyApplianceTemplate" || owner.APIVersion != api.SchemeGroupVersion.String() ||
		probe.Labels[api.LabelSubapp] != api.SubappCheck || probe.Labels[api.LabelCopyApplianceTemplateUID] != string(cat.UID) ||
		probe.Labels[api.LabelMigration] != "" || len(probe.Spec.AttachDisks) != 0 {
		return nil, nil
	}
	return probe, nil
}

// CleanupCheck deletes the check and requeues until the appliance has finalized.
func (r *Reconciler) CleanupCheck(ctx context.Context, cat *api.CopyApplianceTemplate) (time.Duration, error) {
	probe, err := r.GetCheck(ctx, cat)
	if err != nil || probe == nil {
		return 0, err
	}
	return base.SlowReQ, r.DeleteCheck(ctx, probe)
}

// DeleteCheck deletes the observed appliance instance, if not already deleting.
func (r *Reconciler) DeleteCheck(ctx context.Context, probe *api.CopyAppliance) error {
	if !probe.DeletionTimestamp.IsZero() {
		return nil
	}
	err := r.Delete(ctx, probe, client.Preconditions{UID: &probe.UID})
	if k8serr.IsNotFound(err) {
		return nil
	}
	return liberr.Wrap(err)
}

func checkVerdict(cat *api.CopyApplianceTemplate) *libcnd.Condition {
	cnd := cat.Status.FindCondition(checkCondition)
	if cnd != nil && cnd.Status == libcnd.True && len(cnd.Items) == 1 && cnd.Items[0] == checkInput(cat) {
		return cnd
	}
	return nil
}

func checkInput(cat *api.CopyApplianceTemplate) string {
	t := cat.Status.Template
	fields := []string{string(cat.UID), strconv.FormatInt(cat.Generation, 10), t.Moref, t.DiskHash,
		t.ConfigHash, t.BaseContainerImage, Settings.ContainerImage}
	if t.ImportedAt != nil {
		fields = append(fields, t.ImportedAt.UTC().Format(time.RFC3339Nano))
	}
	return fingerprint(fields...)
}

func probeFingerprint(cat *api.CopyApplianceTemplate, input string) string {
	p := cat.Status.Referenced.Provider
	return fingerprint(input, string(p.UID), strconv.FormatInt(p.Generation, 10), p.Status.CopyApplianceSSHPrivateSecret)
}

func fingerprint(fields ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q", fields))))
}
