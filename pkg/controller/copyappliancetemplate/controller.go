package copyappliancetemplate

import (
	"context"

	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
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

// Add registers the copy appliance template controller with the manager.
func Add(mgr manager.Manager) error {
	reconciler := &Reconciler{
		Reconciler: base.Reconciler{
			EventRecorder: mgr.GetEventRecorderFor(Name),
			Client:        mgr.GetClient(),
			Log:           log,
		},
		APIReader: mgr.GetAPIReader(),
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
	return cnt.Watch(
		source.Kind(mgr.GetCache(), &core.Pod{}, copyApplianceTemplateForBuildPodMapper(),
			predicate.NewTypedPredicateFuncs(func(obj *core.Pod) bool {
				_, ok := obj.Labels[api.LabelCopyApplianceTemplate]
				return ok
			})))
}

// Reconciler manages the lifecycle of copy appliance templates.
type Reconciler struct {
	base.Reconciler
	APIReader client.Reader
}

// Reconcile deploys or tears down a template according to its deletion timestamp.
func (r Reconciler) Reconcile(ctx context.Context, request reconcile.Request) (result reconcile.Result, err error) {
	r.Log = logging.WithName(names.SimpleNameGenerator.GenerateName(Name+"|"), "copyApplianceTemplate", request)
	r.Started()
	defer func() {
		result.RequeueAfter = r.Ended(result.RequeueAfter, err)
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

	if !r.NeedsReconcile(cat) {
		result.RequeueAfter, err = r.CleanupCheck(ctx, cat)
		return
	}

	// A finalizer patch can fail schema validation on legacy templates with no folder.
	if validFolderPath(cat.Spec.Folder) {
		err = r.AddFinalizer(ctx, cat)
		if err != nil {
			return
		}
	}
	cat.Status.BeginStagingConditions()
	r.PrepareDeployment(cat)
	err = r.Validate(ctx, cat)
	if err != nil {
		return
	}
	if !cat.Status.HasBlockerCondition() {
		err = r.Deploy(ctx, cat)
		if err != nil {
			return
		}
	}
	r.ResolvePhaseConditions(cat)
	cat.Status.EndStagingConditions()
	r.Record(cat, cat.Status.Conditions)
	cat.Status.ObservedGeneration = cat.Generation
	err = liberr.Wrap(r.Status().Update(ctx, cat))
	if err != nil {
		return
	}
	// Terminal cleanup runs only after the verdict has been persisted.
	result.RequeueAfter = base.SlowReQ
	return
}

// NeedsReconcile reports whether deployment or verification still needs to run.
func (r *Reconciler) NeedsReconcile(cat *api.CopyApplianceTemplate) bool {
	if cat.Status.ObservedGeneration < cat.Generation {
		return true
	}
	switch cat.Status.Phase {
	case api.CopyApplianceTemplatePhaseSucceeded:
		verdict := checkVerdict(cat)
		return verdict == nil || verdict.Reason != api.CopyApplianceCheckPassed
	case api.CopyApplianceTemplatePhaseFailed:
		return cat.Status.FindCondition(api.CopyApplianceChecked) != nil && checkVerdict(cat) == nil
	default:
		return true
	}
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

func copyApplianceTemplateForBuildPodMapper() handler.TypedEventHandler[*core.Pod, reconcile.Request] {
	return handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, pod *core.Pod) []reconcile.Request {
		name := pod.Labels[api.LabelCopyApplianceTemplate]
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
