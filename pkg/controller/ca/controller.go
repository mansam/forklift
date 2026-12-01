package ca

import (
	"context"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/lib/logging"
	"github.com/kubev2v/forklift/pkg/settings"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/storage/names"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const Name = "copy-appliance"

var Settings = &settings.Settings
var log = logging.WithName(Name)

// Add the controller to the manager and watch CopyAppliance resources.
func Add(mgr manager.Manager) error {
	reconciler := &Reconciler{
		Reconciler: base.Reconciler{
			Client:        mgr.GetClient(),
			EventRecorder: mgr.GetEventRecorderFor(Name),
			Log:           log,
		},
	}
	cnt, err := controller.New(
		Name,
		mgr,
		controller.Options{
			MaxConcurrentReconciles: Settings.MaxConcurrentReconciles,
			Reconciler:              reconciler,
		})
	if err != nil {
		log.Trace(err)
		return err
	}
	err = cnt.Watch(
		source.Kind(mgr.GetCache(), &api.CopyAppliance{},
			&handler.TypedEnqueueRequestForObject[*api.CopyAppliance]{},
		))
	if err != nil {
		log.Trace(err)
		return err
	}
	// The appliance is set up by a pod, so the pod's progress is what the
	// PhaseSetupAppliance step is waiting on.
	err = cnt.Watch(
		source.Kind(mgr.GetCache(), &core.Pod{}, applianceForSetupPodMapper(),
			predicate.NewTypedPredicateFuncs(func(obj *core.Pod) bool {
				_, ok := obj.Labels[api.LabelCopyApplianceSetup]
				return ok
			})))
	if err != nil {
		log.Trace(err)
		return err
	}
	return nil
}

// applianceForSetupPodMapper maps a setup pod to the CopyAppliance it was
// created for, which is in the pod's own namespace.
func applianceForSetupPodMapper() handler.TypedEventHandler[*core.Pod, reconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, pod *core.Pod) []reconcile.Request {
		name := pod.Labels[api.LabelCopyApplianceSetup]
		if name == "" {
			return nil
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      name,
			},
		}}
	})
}

var _ reconcile.Reconciler = &Reconciler{}

// Reconciles a CopyAppliance object.
type Reconciler struct {
	base.Reconciler
}

func (r *Reconciler) Reconcile(ctx context.Context, request reconcile.Request) (result reconcile.Result, err error) {
	r.Log = logging.WithName(
		names.SimpleNameGenerator.GenerateName(Name+"|"),
		"copy-appliance",
		request)
	r.Started()
	defer func() {
		result.RequeueAfter = r.Ended(
			result.RequeueAfter,
			err)
		err = nil
	}()

	ca := &api.CopyAppliance{}
	err = r.Get(ctx, request.NamespacedName, ca)
	if err != nil {
		if k8serr.IsNotFound(err) {
			err = nil
		}
		return
	}
	if !ca.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(ca, api.CopyApplianceTemplateFinalizer) {
			return
		}
		result.RequeueAfter, err = r.Teardown(ctx, ca)
		return
	}
	defer func() {
		r.Log.V(2).Info("Conditions.", "all", ca.Status.Conditions)
	}()

	err = r.AddFinalizer(ctx, ca)
	if err != nil {
		return
	}
	ca.Status.BeginStagingConditions()
	err = r.Validate(ctx, ca)
	if err != nil {
		return
	}

	if !ca.Status.HasBlockerCondition() {
		// Deploy may set conditions.
		result.RequeueAfter, err = r.Deploy(ctx, ca)
		if err != nil {
			return
		}
	}

	// End staging conditions.
	ca.Status.EndStagingConditions()

	// Record events.
	r.Record(ca, ca.Status.Conditions)

	// Apply changes.
	ca.Status.ObservedGeneration = ca.Generation
	err = r.Status().Update(ctx, ca)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	// Done
	return
}

// AddFinalizer registers the controller's cleanup responsibility.
func (r *Reconciler) AddFinalizer(ctx context.Context, cat *api.CopyApplianceTemplate) error {
	patch := k8sclient.MergeFromWithOptions(cat.DeepCopy(), k8sclient.MergeFromWithOptimisticLock{})
	if controllerutil.AddFinalizer(cat, api.CopyApplianceTemplateFinalizer) {
		return liberr.Wrap(r.Patch(ctx, cat, patch))
	}
	return nil
}

// RemoveFinalizer removes the controller's finalizer after teardown.
func (r *Reconciler) RemoveFinalizer(ctx context.Context, cat *api.CopyApplianceTemplate) error {
	patch := k8sclient.MergeFromWithOptions(cat.DeepCopy(), k8sclient.MergeFromWithOptimisticLock{})
	if controllerutil.RemoveFinalizer(cat, api.CopyApplianceTemplateFinalizer) {
		return liberr.Wrap(r.Patch(ctx, cat, patch))
	}
	return nil
}
