package copyappliancetemplate

import (
	"context"
	"time"

	"github.com/kubev2v/forklift/pkg/settings"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apiserver/pkg/storage/names"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/lib/logging"
	libref "github.com/kubev2v/forklift/pkg/lib/ref"
)

// Name of the controller, used for its logger and its event source.
const Name = "copy-appliance-template"

// Settings are the forklift settings the controller reads.
var Settings = &settings.Settings

var log = logging.WithName(Name)

// Add registers the copy appliance template controller with the manager.
func Add(mgr manager.Manager) error {
	reconciler := &Reconciler{
		Reconciler: base.Reconciler{
			EventRecorder: mgr.GetEventRecorderFor(Name),
			Client:        mgr.GetClient(),
			Log:           log,
		},
	}
	cnt, err := controller.New(Name, mgr, controller.Options{
		Reconciler:              reconciler,
		MaxConcurrentReconciles: Settings.MaxConcurrentReconciles,
	})
	if err != nil {
		return err
	}
	err = cnt.Watch(
		source.Kind(mgr.GetCache(), &api.CopyApplianceTemplate{}, &handler.TypedEnqueueRequestForObject[*api.CopyApplianceTemplate]{}, &CopyApplianceTemplatePredicate{}))
	if err != nil {
		return err
	}
	err = cnt.Watch(
		source.Kind(mgr.GetCache(), &core.Pod{}, handler.TypedEnqueueRequestForOwner[*core.Pod](
			mgr.GetScheme(),
			mgr.GetRESTMapper(),
			&api.CopyApplianceTemplate{},
			handler.OnlyControllerOwner(),
		),
		))
	if err != nil {
		return err
	}
	err = cnt.Watch(source.Kind(
		mgr.GetCache(),
		&api.CopyAppliance{},
		handler.TypedEnqueueRequestForOwner[*api.CopyAppliance](
			mgr.GetScheme(),
			mgr.GetRESTMapper(),
			&api.CopyApplianceTemplate{},
			handler.OnlyControllerOwner(),
		),
	))
	if err != nil {
		return err
	}
	return cnt.Watch(source.Kind(
		mgr.GetCache(),
		&api.Provider{},
		libref.TypedHandler[*api.Provider](&api.CopyApplianceTemplate{}),
	))
}

// Reconciler manages the lifecycle of copy appliance templates.
type Reconciler struct {
	base.Reconciler
}

// Reconcile deploys or tears down a template according to its deletion timestamp.
func (r Reconciler) Reconcile(ctx context.Context, request reconcile.Request) (result reconcile.Result, err error) {
	r.Log = logging.WithName(
		names.SimpleNameGenerator.GenerateName(Name+"|"),
		"copy-appliance-template",
		request)
	r.Started()
	defer func() {
		result.RequeueAfter = r.Ended(
			result.RequeueAfter,
			err)
		err = nil
	}()

	cat := &api.CopyApplianceTemplate{}
	err = r.Get(ctx, request.NamespacedName, cat)
	if err != nil {
		if k8serr.IsNotFound(err) {
			err = nil
		}
		return
	}
	if !cat.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(cat, api.CopyApplianceTemplateFinalizer) {
			return
		}
		result.RequeueAfter, err = r.Teardown(ctx, cat)
		return
	}
	defer func() {
		r.Log.V(2).Info("Conditions.", "all", cat.Status.Conditions)
	}()

	err = r.AddFinalizer(ctx, cat)
	if err != nil {
		return
	}
	cat.Status.BeginStagingConditions()
	err = r.Validate(ctx, cat)
	if err != nil {
		return
	}

	if !cat.Status.HasBlockerCondition() {
		// Deploy may set conditions.
		result.RequeueAfter, err = r.Deploy(ctx, cat)
		if err != nil {
			return
		}
	}

	// End staging conditions.
	cat.Status.EndStagingConditions()

	// Record events.
	r.Record(cat, cat.Status.Conditions)

	// Apply changes.
	cat.Status.ObservedGeneration = cat.Generation
	err = r.Status().Update(ctx, cat)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	// Done
	return
}

// Teardown waits for the check appliance before deleting the template and its build pods.
func (r *Reconciler) Teardown(ctx context.Context, cat *api.CopyApplianceTemplate) (wait time.Duration, err error) {
	d := Deleter{Client: r.Client, Template: cat}
	err = d.VCenterTemplate(ctx)
	if err != nil {
		// A vCenter cleanup failure does not block Kubernetes cleanup.
		r.Log.Error(err, "Could not delete vCenter template.", "template", cat.Spec.TemplateName)
	}
	err = d.BuildPods(ctx)
	if err != nil {
		return
	}
	err = r.RemoveFinalizer(ctx, cat)
	return
}

// AddFinalizer registers the controller's cleanup responsibility.
func (r *Reconciler) AddFinalizer(ctx context.Context, cat *api.CopyApplianceTemplate) error {
	patch := client.MergeFromWithOptions(cat.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if controllerutil.AddFinalizer(cat, api.CopyApplianceTemplateFinalizer) {
		return liberr.Wrap(r.Patch(ctx, cat, patch))
	}
	return nil
}

// RemoveFinalizer removes the controller's finalizer after teardown.
func (r *Reconciler) RemoveFinalizer(ctx context.Context, cat *api.CopyApplianceTemplate) error {
	patch := client.MergeFromWithOptions(cat.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if controllerutil.RemoveFinalizer(cat, api.CopyApplianceTemplateFinalizer) {
		return liberr.Wrap(r.Patch(ctx, cat, patch))
	}
	return nil
}

type CopyApplianceTemplatePredicate struct {
	predicate.TypedFuncs[*api.CopyApplianceTemplate]
}

func (r CopyApplianceTemplatePredicate) Create(e event.TypedCreateEvent[*api.CopyApplianceTemplate]) bool {
	libref.Mapper.Create(event.CreateEvent{Object: e.Object})
	return true
}

func (r CopyApplianceTemplatePredicate) Update(e event.TypedUpdateEvent[*api.CopyApplianceTemplate]) bool {
	object := e.ObjectNew
	changed := object.Status.ObservedGeneration < object.Generation
	if changed {
		libref.Mapper.Update(event.UpdateEvent{
			ObjectOld: e.ObjectOld,
			ObjectNew: e.ObjectNew,
		})
	}
	return changed || !object.DeletionTimestamp.IsZero()
}

func (r CopyApplianceTemplatePredicate) Delete(e event.TypedDeleteEvent[*api.CopyApplianceTemplate]) bool {
	libref.Mapper.Delete(event.DeleteEvent{Object: e.Object})
	return true
}
