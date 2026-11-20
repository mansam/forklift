package copyappliancetemplate

import (
	"context"
	"fmt"
	"time"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/copyappliance"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/version"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

const checkDeadline = 30 * time.Minute

// Verify creates or observes the diskless check. It returns true only after a
// pass; a false result without error is either pending or recorded as failed on the CAT.
func (r *Reconciler) Verify(ctx context.Context, cat *api.CopyApplianceTemplate) (passed bool, err error) {
	if cat.Status.Template.Moref == "" {
		r.fail(cat, liberr.New("Cannot verify a template without a vSphere managed object reference."))
		return
	}
	verificationDigest := version.VerificationDigest(cat, cat.Status.Referenced.Provider, Settings.ContainerImage)
	m := r.probes(cat)
	probes, err := m.listChecks(ctx)
	if err != nil {
		return
	}
	if len(probes) == 0 {
		cat.Status.Message = "Starting copy appliance verification."
		err = m.createCheck(ctx, verificationDigest)
		return
	}
	if len(probes) > 1 {
		cat.Status.Message = "Removing duplicate check appliances."
		err = m.deleteChecks(ctx, probes...)
		return
	}

	probe := probes[0]
	switch {
	case !probe.DeletionTimestamp.IsZero():
		cat.Status.Message = "Waiting for the previous check appliance to be removed."
		return
	case probe.Annotations[checkInputAnnotation] != verificationDigest:
		cat.Status.Message = "Removing the check appliance for outdated inputs."
		err = m.deleteChecks(ctx, probe)
		return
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
		return
	}
	reason := api.CopyApplianceCheckPassed
	message := "Copy appliance verification passed."
	if failure != "" {
		reason = api.CopyApplianceCheckFailed
		message = fmt.Sprintf("Copy appliance verification failed: %s.", failure)
		r.fail(cat, liberr.New(message))
	}
	cat.Status.SetCondition(libcnd.Condition{
		Type: api.CopyApplianceChecked, Status: libcnd.True, Category: libcnd.Advisory,
		Reason: reason, Message: message, Durable: true, Items: []string{verificationDigest},
	})
	passed = reason == api.CopyApplianceCheckPassed
	return
}
