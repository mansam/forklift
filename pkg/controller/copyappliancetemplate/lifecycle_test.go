package copyappliancetemplate

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
)

var _ = Describe("CopyApplianceTemplate teardown", func() {
	const otherFinalizer = "test.example/retained"
	var cat *api.CopyApplianceTemplate
	var pod *core.Pod
	var builder *fake.ClientBuilder

	BeforeEach(func() {
		now := meta.Now()
		cat = &api.CopyApplianceTemplate{
			ObjectMeta: meta.ObjectMeta{
				Namespace:         "test",
				Name:              "template",
				Generation:        1,
				DeletionTimestamp: &now,
				Finalizers:        []string{api.CopyApplianceTemplateFinalizer, otherFinalizer},
			},
			Status: api.CopyApplianceTemplateStatus{
				Phase:              api.CopyApplianceTemplatePhaseSucceeded,
				ObservedGeneration: 1,
			},
		}
		pod = &core.Pod{ObjectMeta: meta.ObjectMeta{
			Name: "build", Namespace: cat.Namespace,
			Labels: map[string]string{api.LabelCopyApplianceTemplate: cat.Name},
		}}
		scheme := runtime.NewScheme()
		Expect(core.AddToScheme(scheme)).To(Succeed())
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		builder = fake.NewClientBuilder().WithScheme(scheme).WithObjects(cat, pod)
	})

	It("handles deletion of a finished template and leaves other resources alone", func(ctx SpecContext) {
		old := cat.DeepCopy()
		old.DeletionTimestamp = nil
		p := CopyApplianceTemplatePredicate{}
		Expect(p.Update(event.TypedUpdateEvent[*api.CopyApplianceTemplate]{ObjectOld: old, ObjectNew: cat})).To(BeTrue())
		other := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: cat.Namespace, Name: "unrelated"}}
		cl := builder.WithObjects(other).Build()
		r := Reconciler{Reconciler: base.Reconciler{Client: cl}}
		key := client.ObjectKeyFromObject(cat)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8serr.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(pod), &core.Pod{}))).To(BeTrue())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(other), &core.Pod{})).To(Succeed())
		current := &api.CopyApplianceTemplate{}
		Expect(cl.Get(ctx, key, current)).To(Succeed())
		Expect(current.Finalizers).To(ConsistOf(otherFinalizer))
	})

	It("retains the finalizer when build pod deletion fails", func(ctx SpecContext) {
		cl := builder.WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
				return errors.New("API unavailable")
			},
		}).Build()
		r := Reconciler{Reconciler: base.Reconciler{Client: cl}}
		key := client.ObjectKeyFromObject(cat)
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(base.SlowReQ))
		current := &api.CopyApplianceTemplate{}
		Expect(cl.Get(ctx, key, current)).To(Succeed())
		Expect(current.Finalizers).To(ContainElement(api.CopyApplianceTemplateFinalizer))
	})
})
