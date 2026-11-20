package copyappliancetemplate

import (
	"context"
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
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
	var provider *api.Provider
	var deps []client.Object
	var builder *fake.ClientBuilder

	BeforeEach(func() {
		ptype := api.VSphere
		provider = &api.Provider{
			ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "vcenter"},
			Spec: api.ProviderSpec{
				Type:     &ptype,
				Secret:   core.ObjectReference{Namespace: "test", Name: "creds"},
				Settings: map[string]string{api.Datacenter: "dc"},
			},
			Status: api.ProviderStatus{CopyApplianceSSHPublicSecret: "ssh"},
		}
		provider.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required})
		deps = []client.Object{
			provider,
			&core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "creds"}, Data: map[string][]byte{"user": []byte("test"), "password": []byte("test")}},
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
			Status: api.CopyApplianceTemplateStatus{Stage: api.StageBuildAndUpload, ObservedGeneration: 2},
		}
		scheme := runtime.NewScheme()
		Expect(core.AddToScheme(scheme)).To(Succeed())
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		builder = fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tpl, provider)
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
		tpl.Status.ObservedGeneration = tpl.Generation - 1
		tpl.Status.Phase = api.CopyApplianceTemplatePhaseSucceeded
		tpl.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required})
		cl := builder.WithObjects(tpl).Build()

		_, status := pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.IsReady()).To(BeFalse())
		Expect(status.HasCondition(templateNameNotValid, folderNotValid, datastoreNotValid, networkNotValid)).To(BeTrue())
		Expect(status.ObservedGeneration).To(Equal(tpl.Generation))
	})

	It("reports a missing folder on a legacy template without a finalizer", func(ctx SpecContext) {
		tpl.Spec.Folder = ""
		tpl.Finalizers = nil
		cl := builder.WithObjects(tpl).WithObjects(deps...).WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return k8serr.NewInvalid(api.SchemeGroupVersion.WithKind("CopyApplianceTemplate").GroupKind(), tpl.Name,
					field.ErrorList{field.Required(field.NewPath("spec", "folder"), "")})
			},
		}).Build()

		_, status := pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		cnd := status.FindCondition(folderNotValid)
		Expect(cnd).NotTo(BeNil())
		Expect(cnd.Reason).To(Equal(validation.NotSet))
	})

	DescribeTable("blocks a template with an invalid folder path", func(ctx SpecContext, folder string) {
		tpl.Spec.Folder = folder
		cl := builder.WithObjects(tpl).WithObjects(deps...).Build()

		_, status := pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.HasCondition(folderNotValid)).To(BeTrue())
	},
		Entry("relative path", "dc/vm"),
		Entry("inventory root", "/"),
		Entry("double leading slash", "//dc/vm"),
	)

	DescribeTable("retries missing dependencies without a spec change", func(ctx SpecContext, missing int, condition string) {
		cl := builder.WithObjects(tpl).WithObjects(deps[:missing]...).WithObjects(deps[missing+1:]...).Build()
		result, status := pass(ctx, cl)
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.HasCondition(api.CopyApplianceTemplateFailed)).To(BeFalse())
		cnd := status.FindCondition(condition)
		Expect(cnd).NotTo(BeNil())
		Expect(cnd.Reason).To(Equal(validation.NotFound))

		Expect(cl.Create(ctx, deps[missing])).To(Succeed())
		_, status = pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhaseRunning))
		Expect(status.IsReady()).To(BeFalse())
		Expect(status.BuildPod).NotTo(BeNil())
		Expect(status.HasBlockerCondition()).To(BeFalse())
	},
		Entry("provider", 0, validation.ProviderNotValid),
		Entry("credentials secret", 1, providerSecretNotValid),
		Entry("SSH public key secret", 2, sshSecretNotValid),
	)

	DescribeTable("blocks before later validation when vCenter credentials are incomplete", func(ctx SpecContext, key string) {
		delete(deps[1].(*core.Secret).Data, key)
		cl := builder.WithObjects(tpl).WithObjects(deps[:2]...).Build()

		_, status := pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.HasCondition(providerSecretNotValid)).To(BeTrue())
		Expect(status.HasCondition(sshSecretNotValid)).To(BeFalse())
		Expect(status.BuildPod).To(BeNil())
	}, Entry("no user", "user"), Entry("no password", "password"))

	It("blocks deployment for an unsupported provider", func(ctx SpecContext) {
		provider.Spec.Settings = nil
		cl := builder.WithObjects(tpl).WithObjects(deps...).Build()

		_, status := pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		cnd := status.FindCondition(validation.ProviderNotValid)
		Expect(cnd).NotTo(BeNil())
		Expect(cnd.Reason).To(Equal(validation.TypeNotValid))
	})

	It("starts deployment when its provider becomes ready without a CAT spec change", func(ctx SpecContext) {
		provider.Status.DeleteCondition(libcnd.Ready)
		tpl.Status.Stage = api.StageBuildAndUpload
		cl := builder.WithObjects(tpl).WithObjects(deps...).Build()

		result, status := pass(ctx, cl)
		Expect(result.RequeueAfter).To(Equal(base.SlowReQ))
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(status.HasCondition(validation.ProviderNotReady)).To(BeTrue())
		Expect(status.BuildPod).To(BeNil())

		Expect(cl.Get(ctx, client.ObjectKeyFromObject(provider), provider)).To(Succeed())
		provider.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required})
		Expect(cl.Status().Update(ctx, provider)).To(Succeed())

		_, status = pass(ctx, cl)
		Expect(status.Phase).To(Equal(api.CopyApplianceTemplatePhaseRunning))
		Expect(status.HasBlockerCondition()).To(BeFalse())
		Expect(status.BuildPod).NotTo(BeNil())
	})

	DescribeTable("retries an API read error without persisting a validation condition", func(ctx SpecContext, dep int) {
		tpl.Status.ObservedGeneration = tpl.Generation - 1
		cl := builder.WithObjects(tpl).WithObjects(deps...).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key == client.ObjectKeyFromObject(deps[dep]) {
					return errors.New("API unavailable")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()
		result, status := pass(ctx, cl)
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(status.HasBlockerCondition()).To(BeFalse())
		Expect(status.ObservedGeneration).To(Equal(tpl.Status.ObservedGeneration))
	},
		Entry("provider", 0),
		Entry("credentials secret", 1),
		Entry("SSH public key secret", 2),
	)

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
