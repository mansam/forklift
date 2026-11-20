package copyappliancetemplate

import (
	"context"
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

var _ = Describe("CopyApplianceTemplate deployment", func() {
	var tpl *api.CopyApplianceTemplate
	var deps []client.Object
	var builder *fake.ClientBuilder

	BeforeEach(func() {
		ptype := api.VSphere
		provider := &api.Provider{
			ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "vcenter"},
			Spec: api.ProviderSpec{
				Type:     &ptype,
				Secret:   core.ObjectReference{Namespace: "test", Name: "creds"},
				Settings: map[string]string{api.Datacenter: "dc"},
			},
			Status: api.ProviderStatus{CopyApplianceSSHPublicSecret: "ssh"},
		}
		deps = []client.Object{
			provider,
			&core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "creds"}},
			&core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "ssh"}, Data: map[string][]byte{"public-key": []byte("test key")}},
		}
		tpl = &api.CopyApplianceTemplate{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "test", Name: provider.CopyApplianceTemplateName(), Generation: 2,
				Finalizers: []string{api.CopyApplianceTemplateFinalizer},
			},
			Spec: api.CopyApplianceTemplateSpec{
				Provider:     core.ObjectReference{Namespace: provider.Namespace, Name: provider.Name},
				TemplateName: provider.CopyApplianceTemplateName(),
				BaseDisk:     api.CopyApplianceTemplateBaseDisk{ContainerImage: "example.com/base:latest"},
				Datastore:    "/dc/datastore/store",
				Network:      "/dc/network/net",
				Folder:       "/dc/vm",
				Resources:    api.CopyApplianceTemplateResources{CPU: 2, MemoryMiB: 4096},
			},
			Status: api.CopyApplianceTemplateStatus{Stage: api.StageTemplateFinished, ObservedGeneration: 1},
		}
		scheme := runtime.NewScheme()
		Expect(core.AddToScheme(scheme)).To(Succeed())
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		builder = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tpl)
	})

	pass := func(ctx context.Context, cl client.Client) (reconcile.Result, api.CopyApplianceTemplateStatus) {
		r := Reconciler{Reconciler: base.Reconciler{Client: cl, EventRecorder: record.NewFakeRecorder(10)}}
		key := client.ObjectKeyFromObject(tpl)
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		current := &api.CopyApplianceTemplate{}
		Expect(cl.Get(ctx, key, current)).To(Succeed())
		return result, current.Status
	}

	It("resolves dependencies without including them in persisted status", func(ctx SpecContext) {
		cl := builder.WithObjects(deps...).Build()
		r := Reconciler{Reconciler: base.Reconciler{Client: cl}}
		Expect(r.Validate(ctx, tpl)).To(Succeed())
		Expect(tpl.Status.Referenced.Provider).NotTo(BeNil())
		Expect(tpl.Status.Referenced.Provider.Name).To(Equal(deps[0].GetName()))
		Expect(tpl.Status.Referenced.Credentials).NotTo(BeNil())
		Expect(tpl.Status.Referenced.Credentials.Name).To(Equal(deps[1].GetName()))
		Expect(tpl.Status.Referenced.SSHPublicKey).To(Equal("test key"))

		data, err := json.Marshal(tpl)
		Expect(err).NotTo(HaveOccurred())
		persisted := &api.CopyApplianceTemplate{}
		Expect(json.Unmarshal(data, persisted)).To(Succeed())
		Expect(persisted.Status.Referenced).To(BeZero())
	})

	It("records missing fields and removes stale Ready on a spec change", func(ctx SpecContext) {
		tpl.Spec.TemplateName, tpl.Spec.Folder = "", ""
		tpl.Spec.Datastore, tpl.Spec.Network = "", ""
		tpl.Status.Phase = api.CopyApplianceTemplatePhaseSucceeded
		tpl.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required})
		cl := builder.WithObjects(tpl).Build()

		_, status := pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.IsReady()).To(BeFalse())
		Expect(status.HasCondition(templateNameNotValid, folderNotValid, datastoreNotValid, networkNotValid)).To(BeTrue())
		Expect(status.ObservedGeneration).To(Equal(tpl.Generation))
	})

	DescribeTable("retries missing dependencies without a spec change", func(ctx SpecContext, present int, condition string) {
		cl := builder.WithObjects(tpl).WithObjects(deps[:present]...).Build()
		result, status := pass(ctx, cl)
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.HasCondition(api.CopyApplianceTemplateFailed)).To(BeFalse())
		cnd := status.FindCondition(condition)
		Expect(cnd).NotTo(BeNil())
		Expect(cnd.Reason).To(Equal(validation.NotFound))

		for _, dep := range deps[present:] {
			Expect(cl.Create(ctx, dep)).To(Succeed())
		}
		_, status = pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhaseSucceeded))
		Expect(status.IsReady()).To(BeTrue())
		Expect(status.HasBlockerCondition()).To(BeFalse())
	},
		Entry("provider", 0, validation.ProviderNotValid),
		Entry("credentials secret", 1, providerSecretNotValid),
		Entry("SSH public key secret", 2, sshSecretNotValid),
	)

	It("retries an API read error without persisting a validation condition", func(ctx SpecContext) {
		cl := builder.WithObjects(tpl).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, provider := obj.(*api.Provider); provider {
					return errors.New("API unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		result, status := pass(ctx, cl)
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(status.HasBlockerCondition()).To(BeFalse())
		Expect(status.ObservedGeneration).To(Equal(tpl.Status.ObservedGeneration))
	})

	It("creates a build pod and reuses it while the upload is running", func(ctx SpecContext) {
		tpl.Finalizers = nil
		tpl.UID = "template"
		tpl.Status.Stage = api.StageBuildAndUpload
		cl := builder.WithObjects(tpl).WithObjects(deps...).Build()

		result, status := pass(ctx, cl)
		Expect(result.RequeueAfter).To(Equal(base.SlowReQ))
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhaseRunning))
		Expect(status.BuildPod).NotTo(BeNil())
		pod := &core.Pod{}
		Expect(cl.Get(ctx, client.ObjectKey{Namespace: status.BuildPod.Namespace, Name: status.BuildPod.Name}, pod)).To(Succeed())
		Expect(meta.IsControlledBy(pod, tpl)).To(BeTrue())
		current := &api.CopyApplianceTemplate{}
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(tpl), current)).To(Succeed())
		Expect(current.Finalizers).To(ContainElement(api.CopyApplianceTemplateFinalizer))

		pod.Status.Phase = core.PodRunning
		Expect(cl.Status().Update(ctx, pod)).To(Succeed())
		_, status = pass(ctx, cl)
		Expect(status.BuildPod.Name).To(Equal(pod.Name))
		Expect(status.Stage).To(Equal(api.StageBuildAndUpload))
	})

	It("reports a not-ready inventory as a condition", func() {
		err := liberr.Wrap(web.ProviderNotReadyError{})
		r := Reconciler{}
		Expect(r.validateInventoryResult(tpl, err)).To(Succeed())
		Expect(tpl.Status.HasCondition(validation.ProviderNotReady)).To(BeTrue())
	})
})
