package plan

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"

	k8snet "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi/simulator"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	kubeconfig "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/version"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	"github.com/kubev2v/forklift/pkg/settings"
)

var _ = Describe("Plan copy appliance readiness", func() {
	var p *api.Plan
	var src *api.Provider
	var cat *api.CopyApplianceTemplate
	var objects []client.Object

	BeforeEach(func() {
		previous := settings.Settings
		DeferCleanup(func() { settings.Settings = previous })
		settings.Settings.Features.CopyAppliance = true
		settings.Settings.ContainerImage = "registry.example.com/copy-appliance:latest"
		settings.Settings.VddkImage = ""

		const ns = "forklift"
		ready := libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required}
		secret := &core.Secret{
			ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: "vcenter-credentials"},
			Data: map[string][]byte{
				"user": []byte("test"), "password": []byte("test"), "insecureSkipVerify": []byte("true"),
			},
		}
		src = &api.Provider{ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: "vcenter", UID: "provider-uid", Generation: 2}}
		src.Spec.Type = ptr.To(api.VSphere)
		src.Spec.Secret = core.ObjectReference{Namespace: ns, Name: secret.Name}
		src.Spec.URL = startPlanProviderAPIs(ns)
		src.Status.CopyApplianceSSHPrivateSecret = "private"
		src.Status.SetCondition(ready)
		dst := &api.Provider{ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: "host"}}
		dst.Spec.Type = ptr.To(api.OpenShift)
		dst.Status.SetCondition(ready)
		net := &api.NetworkMap{ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: "network"}}
		net.Status.SetCondition(ready)
		storage := &api.StorageMap{ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: "storage"}}
		storage.Status.SetCondition(ready)
		p = &api.Plan{ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: "plan", Generation: 1}}
		p.Spec.TargetNamespace = ns
		p.Spec.Provider.Source = core.ObjectReference{Namespace: ns, Name: src.Name}
		p.Spec.Provider.Destination = core.ObjectReference{Namespace: ns, Name: dst.Name}
		p.Spec.Map.Network = core.ObjectReference{Namespace: ns, Name: net.Name}
		p.Spec.Map.Storage = core.ObjectReference{Namespace: ns, Name: storage.Name}
		cat = &api.CopyApplianceTemplate{ObjectMeta: meta.ObjectMeta{Namespace: ns, Name: src.CopyApplianceTemplateName(), UID: "cat-uid", Generation: 2}}
		cat.Spec.Provider = core.ObjectReference{Namespace: ns, Name: src.Name}
		cat.Status.ObservedGeneration = cat.Generation
		cat.Status.Phase = api.CopyApplianceTemplatePhaseSucceeded
		cat.Status.Template.Moref = "vm-100"
		cat.Status.SetCondition(ready, libcnd.Condition{
			Type: api.CopyApplianceChecked, Status: libcnd.True, Category: libcnd.Advisory,
			Reason: api.CopyApplianceCheckPassed, Durable: true,
			Items: []string{version.VerificationDigest(cat, src, settings.Settings.ContainerImage)},
		})
		objects = []client.Object{p, src, dst, net, storage, secret}
	})

	It("waits for template verification before the Plan becomes ready", func(ctx SpecContext) {
		verdict := *cat.Status.FindCondition(api.CopyApplianceChecked)
		cat.Status.DeleteCondition(api.CopyApplianceChecked, libcnd.Ready)
		cat.Status.Phase = api.CopyApplianceTemplatePhaseRunning
		r := planReadinessReconciler(p, append(objects, cat))
		result := reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeFalse())
		Expect(p.Status.HasCondition(CopyApplianceTemplateNotReady)).To(BeTrue())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		Expect(r.Get(ctx, client.ObjectKeyFromObject(cat), cat)).To(Succeed())
		cat.Status.Phase = api.CopyApplianceTemplatePhaseSucceeded
		cat.Status.SetCondition(verdict, libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required})
		Expect(r.Status().Update(ctx, cat)).To(Succeed())
		reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeTrue())
		Expect(p.Status.HasCondition(CopyApplianceTemplateNotReady)).To(BeFalse())
	})

	DescribeTable("blocks a Plan on unusable template status", func(ctx SpecContext, change func(*api.CopyApplianceTemplate)) {
		change(cat)
		r := planReadinessReconciler(p, append(objects, cat))
		reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeFalse())
		Expect(p.Status.HasCondition(CopyApplianceTemplateNotReady)).To(BeTrue())
	},
		Entry("Ready is False", func(c *api.CopyApplianceTemplate) {
			c.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.False})
		}),
		Entry("Ready applies to the previous generation", func(c *api.CopyApplianceTemplate) {
			c.Generation++
		}),
		Entry("the managed object reference is missing", func(c *api.CopyApplianceTemplate) {
			c.Status.Template.Moref = ""
		}),
		Entry("the CAT is being deleted", func(c *api.CopyApplianceTemplate) {
			now := meta.Now()
			c.DeletionTimestamp = &now
			c.Finalizers = []string{api.CopyApplianceTemplateFinalizer}
		}),
		Entry("the CAT references a different provider", func(c *api.CopyApplianceTemplate) {
			c.Spec.Provider.Name = "other-provider"
		}),
		Entry("the verified artifact changed", func(c *api.CopyApplianceTemplate) {
			c.Status.Template.Moref = "vm-101"
		}),
		Entry("the verification verdict reports failure", func(c *api.CopyApplianceTemplate) {
			c.Status.SetCondition(libcnd.Condition{
				Type: api.CopyApplianceChecked, Status: libcnd.True, Category: libcnd.Advisory,
				Reason: api.CopyApplianceCheckFailed, Durable: true,
			})
		}),
	)

	DescribeTable("blocks on stale or unusable probe inputs without waiting for CAT reconciliation", func(ctx SpecContext, change func(*api.Provider)) {
		change(src)
		r := planReadinessReconciler(p, append(objects, cat))
		reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeFalse())
		Expect(p.Status.HasCondition(CopyApplianceTemplateNotReady)).To(BeTrue())
	},
		Entry("a replacement Provider with the same name", func(p *api.Provider) { p.UID = "replacement-uid" }),
		Entry("a new Provider generation", func(p *api.Provider) { p.Generation++ }),
		Entry("a new resource pool", func(p *api.Provider) {
			p.Spec.Settings = map[string]string{api.CopyApplianceResourcePool: "/DC0/host/cluster/Resources/Appliances"}
		}),
		Entry("a different private Secret reference", func(p *api.Provider) { p.Status.CopyApplianceSSHPrivateSecret = "other-private" }),
		Entry("a different appliance image", func(_ *api.Provider) { settings.Settings.ContainerImage = "registry.example.com/copy-appliance:v2" }),
		Entry("an invalid appliance image", func(_ *api.Provider) { settings.Settings.ContainerImage = "copy-appliance:v2" }),
	)

	It("reports a missing template as a dependency blocker", func(ctx SpecContext) {
		r := planReadinessReconciler(p, objects)
		reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeFalse())
		Expect(p.Status.HasCondition(CopyApplianceTemplateNotReady)).To(BeTrue())
		Expect(p.Status.FindCondition(CopyApplianceTemplateNotReady).Reason).To(Equal(NotFound))
	})

	It("blocks on an unready source Provider even when the template is verified", func(ctx SpecContext) {
		src.Status.DeleteCondition(libcnd.Ready)
		r := planReadinessReconciler(p, append(objects, cat))
		reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeFalse())
		Expect(p.Status.HasCondition(validation.SourceProviderNotReady)).To(BeTrue())
	})

	It("does not require a template when the Plan does not use copy appliances", func(ctx SpecContext) {
		settings.Settings.Features.CopyAppliance = false
		r := planReadinessReconciler(p, objects)
		reconcilePlanReadiness(ctx, r, p)
		Expect(p.Status.IsReady()).To(BeTrue())
	})
})

func planReadinessReconciler(p *api.Plan, objects []client.Object) Reconciler {
	s := newTestScheme()
	Expect(api.SchemeBuilder.AddToScheme(s)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(s).
		WithStatusSubresource(p, &api.CopyApplianceTemplate{}).WithObjects(objects...).Build()
	return Reconciler{Reconciler: base.Reconciler{Client: c, EventRecorder: record.NewFakeRecorder(10)}, APIReader: c}
}

func reconcilePlanReadiness(ctx SpecContext, r Reconciler, p *api.Plan) reconcile.Result {
	key := client.ObjectKeyFromObject(p)
	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	Expect(err).NotTo(HaveOccurred())
	Expect(r.Get(ctx, key, p)).To(Succeed())
	Expect(p.Status.ObservedGeneration).To(Equal(p.Generation))
	return result
}

func startPlanProviderAPIs(ns string) string {
	// Reconcile lists destination NADs and connects to vSphere for a ready Plan.
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api":
			_, _ = fmt.Fprint(w, `{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`)
		case "/apis":
			_, _ = fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"k8s.cni.cncf.io","versions":[{"groupVersion":"k8s.cni.cncf.io/v1","version":"v1"}]}]}`)
		case "/apis/k8s.cni.cncf.io/v1":
			_, _ = fmt.Fprint(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"k8s.cni.cncf.io/v1","resources":[{"name":"network-attachment-definitions","kind":"NetworkAttachmentDefinition","namespaced":true}]}`)
		case "/apis/k8s.cni.cncf.io/v1/namespaces/" + ns + "/network-attachment-definitions":
			_, _ = fmt.Fprint(w, `{"kind":"NetworkAttachmentDefinitionList","apiVersion":"k8s.cni.cncf.io/v1","items":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	DeferCleanup(apiServer.Close)
	s := scheme.Scheme
	scheme.Scheme = newTestScheme()
	DeferCleanup(func() { scheme.Scheme = s })
	Expect(k8snet.AddToScheme(scheme.Scheme)).To(Succeed())
	config := kubeconfig.Config{
		Clusters:       map[string]*kubeconfig.Cluster{"test": {Server: apiServer.URL}},
		Contexts:       map[string]*kubeconfig.Context{"test": {Cluster: "test"}},
		CurrentContext: "test",
	}
	file := filepath.Join(GinkgoT().TempDir(), "config")
	Expect(clientcmd.WriteToFile(config, file)).To(Succeed())
	GinkgoT().Setenv("KUBECONFIG", file)

	m := simulator.ESX()
	Expect(m.Create()).To(Succeed())
	DeferCleanup(m.Remove)
	server := m.Service.NewServer()
	DeferCleanup(server.Close)
	return server.URL.String()
}
