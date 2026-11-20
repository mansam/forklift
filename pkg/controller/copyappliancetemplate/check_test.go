package copyappliancetemplate

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/simulator"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	model "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/version"
	templatevsphere "github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
)

var _ = Describe("CopyApplianceTemplate verification", func() {
	var cat *api.CopyApplianceTemplate
	var provider *api.Provider
	var builder *fake.ClientBuilder
	var credentials *core.Secret
	var inventoryByKey map[string]any
	var serving bool

	BeforeEach(func() {
		previous := *Settings
		DeferCleanup(func() { *Settings = previous })
		serving = false
		inventoryByKey = map[string]any{
			"vm-900":    map[string]any{"id": "vm-900", "parent": map[string]string{"kind": "Folder", "id": "group-1"}, "host": "host-1"},
			"group-1":   map[string]string{"id": "group-1", "datacenter": "dc-1"},
			"dc-1":      map[string]string{"id": "dc-1", "path": "/DC0"},
			"host-1":    map[string]string{"id": "host-1", "cluster": "cluster-1"},
			"cluster-1": map[string]string{"id": "cluster-1", "path": "/DC0/host/cluster"},
		}
		Settings.ContainerImage = "quay.io/example/appliance:v1"
		provider = &api.Provider{
			ObjectMeta: meta.ObjectMeta{Name: "vcenter", Namespace: "test", UID: "provider-uid"},
			Spec: api.ProviderSpec{
				Type: ptr.To(api.VSphere), Settings: map[string]string{api.Datacenter: "DC0"},
				Secret: core.ObjectReference{Namespace: "test", Name: "creds"},
			},
			Status: api.ProviderStatus{CopyApplianceSSHPublicSecret: "public", CopyApplianceSSHPrivateSecret: "private"},
		}
		provider.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True})
		cat = &api.CopyApplianceTemplate{
			ObjectMeta: meta.ObjectMeta{Name: "template", Namespace: "test", UID: "cat-uid", Generation: 1},
			Spec: api.CopyApplianceTemplateSpec{
				Provider:     core.ObjectReference{Namespace: "test", Name: "vcenter"},
				TemplateName: "template", Folder: "/DC0/vm", Datastore: "/DC0/datastore/ds", Network: "/DC0/network/net",
				BaseDisk: api.CopyApplianceTemplateBaseDisk{ContainerImage: "quay.io/example/base:v1"},
			},
			Status: api.CopyApplianceTemplateStatus{
				Phase: api.CopyApplianceTemplatePhaseRunning, Stage: api.StageTemplateFinished, ObservedGeneration: 1,
				Template: api.TemplateStatus{Moref: "vm-900"},
			},
		}
		scheme := runtime.NewScheme()
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		Expect(core.AddToScheme(scheme)).To(Succeed())
		credentials = &core.Secret{
			ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "creds"},
			Data:       map[string][]byte{"user": []byte("test"), "password": []byte("test")},
		}
		builder = fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(cat, provider, &api.CopyAppliance{}).
			WithObjects(provider, credentials,
				&core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "test", Name: "public"}, Data: map[string][]byte{"public-key": []byte("test key")}},
			)
	})

	advance := func(ctx SpecContext, cl client.Client) reconcile.Result {
		if !serving {
			serveCheckInventory(inventoryByKey)
			serving = true
		}
		r := Reconciler{Reconciler: base.Reconciler{Client: cl, EventRecorder: record.NewFakeRecorder(20)}}
		key := client.ObjectKeyFromObject(cat)
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(cl.Get(ctx, key, cat)).To(Succeed())
		return result
	}
	probes := func(ctx SpecContext, cl client.Client) []api.CopyAppliance {
		list := &api.CopyApplianceList{}
		Expect(cl.List(ctx, list)).To(Succeed())
		return list.Items
	}
	start := func(ctx SpecContext, cl client.Client) *api.CopyAppliance {
		advance(ctx, cl)
		Expect(cat.Status.IsReady()).To(BeFalse())
		Expect(cat.Status.Phase).To(Equal(api.CopyApplianceTemplatePhaseRunning))
		items := probes(ctx, cl)
		Expect(items).To(HaveLen(1))
		probe := &items[0]
		probe.CreationTimestamp = meta.Now()
		Expect(cl.Update(ctx, probe)).To(Succeed())
		return probe
	}
	outcome := func(ctx SpecContext, cl client.Client, probe *api.CopyAppliance, phase string, ready bool) {
		probe.Status.Phase = phase
		switch {
		case ready:
			probe.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True})
		case phase == api.PhaseDeployFailed:
			probe.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.False, Category: libcnd.Error, Message: "guest network unavailable"})
		}
		Expect(cl.Status().Update(ctx, probe)).To(Succeed())
	}

	It("verifies a legacy successful CAT without rebuilding it", func(ctx SpecContext) {
		cat.Status.Phase = api.CopyApplianceTemplatePhaseSucceeded
		cat.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True})
		provider.Status.DeleteCondition(libcnd.Ready)
		cl := builder.WithObjects(cat).Build()
		advance(ctx, cl)
		Expect(cat.Status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(cat.Status.IsReady()).To(BeFalse())
		Expect(probes(ctx, cl)).To(BeEmpty())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(provider), provider)).To(Succeed())
		provider.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True})
		Expect(cl.Status().Update(ctx, provider)).To(Succeed())

		spec := cat.Spec.DeepCopy()
		probe := start(ctx, cl)
		Expect(cat.Status.Template.Moref).To(Equal("vm-900"))
		Expect(cat.Status.BuildPod).To(BeNil())
		Expect(cat.Spec).To(Equal(*spec))
		Expect(meta.IsControlledBy(probe, cat)).To(BeTrue())
		Expect(probe.Spec.AttachDisks).To(BeEmpty())
		Expect(probe.Namespace).To(Equal(cat.Namespace))
		advance(ctx, cl)
		Expect(probes(ctx, cl)).To(HaveLen(1))
		Expect(cat.Status.Phase).To(Equal(api.CopyApplianceTemplatePhaseRunning))
	})

	DescribeTable("verifies the vSphere template after deployment", func(ctx SpecContext, reuse bool) {
		moref := simulateCheckArtifact(ctx, cat, provider, credentials, inventoryByKey)
		cat.Status = api.CopyApplianceTemplateStatus{ObservedGeneration: cat.Generation}
		var pod *core.Pod
		if !reuse {
			cat.Status.Stage = api.StageBuildAndUpload
			pod = &core.Pod{
				ObjectMeta: meta.ObjectMeta{Name: "upload", Namespace: cat.Namespace,
					Labels: map[string]string{api.LabelCopyApplianceTemplate: cat.Name}},
				Status: core.PodStatus{Phase: core.PodSucceeded},
			}
			builder.WithObjects(pod)
		}
		cl := builder.WithObjects(cat).Build()
		advance(ctx, cl)
		Expect(cat.Status.Template.Moref).To(Equal(moref))
		Expect(cat.Status.IsReady()).To(BeFalse())
		probe := start(ctx, cl)
		Expect(probe.Spec.Template).To(Equal(path.Join(cat.Spec.Folder, cat.Spec.TemplateName)))
		outcome(ctx, cl, probe, api.PhaseReleased, true)
		if reuse {
			// The result from before the spec edit must not certify the new generation.
			cat.Generation++
			cat.Spec.BuilderImage = "quay.io/example/builder:v2"
			Expect(cl.Update(ctx, cat)).To(Succeed())
			advance(ctx, cl)
			Expect(cat.Status.IsReady()).To(BeFalse())
			Expect(probes(ctx, cl)).To(BeEmpty())
			advance(ctx, cl)
			Expect(cat.Status.Template.Moref).To(Equal(moref))
			probe = start(ctx, cl)
			Expect(probe.Status.Phase).To(BeEmpty())
			outcome(ctx, cl, probe, api.PhaseReleased, true)
		}
		advance(ctx, cl)
		Expect(cat.Status.IsReady()).To(BeTrue())
	}, Entry("after an upload pod completes", false), Entry("after reusing an existing template, including after a spec edit", true))

	DescribeTable("requires an actual probe verdict",
		func(ctx SpecContext, phase string, ready, expired bool, want api.CopyApplianceTemplatePhase, message string) {
			cl := builder.WithObjects(cat).Build()
			probe := start(ctx, cl)
			if expired {
				probe.CreationTimestamp = meta.NewTime(time.Now().Add(-31 * time.Minute))
				Expect(cl.Update(ctx, probe)).To(Succeed())
			}
			outcome(ctx, cl, probe, phase, ready)
			advance(ctx, cl)
			Expect(cat.Status.Phase).To(Equal(want))
			Expect(cat.Status.IsReady()).To(Equal(want == api.CopyApplianceTemplatePhaseSucceeded))
			Expect(cat.Status.Message).To(ContainSubstring(message))
		},
		Entry("DeployCompleted and Ready", api.PhaseDeployCompleted, true, false, api.CopyApplianceTemplatePhaseSucceeded, "ready"),
		Entry("Released and Ready", api.PhaseReleased, true, false, api.CopyApplianceTemplatePhaseSucceeded, "ready"),
		Entry("Released but not Ready", api.PhaseReleased, false, false, api.CopyApplianceTemplatePhaseRunning, api.PhaseReleased),
		Entry("deployment failure", api.PhaseDeployFailed, false, false, api.CopyApplianceTemplatePhaseFailed, "guest network unavailable"),
		Entry("verification timeout", api.PhaseWaitForNetwork, false, true, api.CopyApplianceTemplatePhaseFailed, "within 30m0s"),
	)

	DescribeTable("reverifies a settled template in place when probe inputs change",
		func(ctx SpecContext, phase string, ready bool, change func(*api.Provider)) {
			cl := builder.WithObjects(cat).Build()
			probe := start(ctx, cl)
			outcome(ctx, cl, probe, phase, ready)
			advance(ctx, cl)
			Expect(cat.Status.HasCondition(api.CopyApplianceChecked)).To(BeTrue())
			advance(ctx, cl)
			Expect(probes(ctx, cl)).To(BeEmpty())
			Expect(advance(ctx, cl).RequeueAfter).To(Equal(base.LongReQ))

			artifact := cat.Status.Template
			spec := cat.Spec.DeepCopy()
			Expect(cl.Get(ctx, client.ObjectKeyFromObject(provider), provider)).To(Succeed())
			change(provider)
			updatedStatus := provider.Status.DeepCopy()
			Expect(cl.Update(ctx, provider)).To(Succeed())
			provider.Status = *updatedStatus
			Expect(cl.Status().Update(ctx, provider)).To(Succeed())
			probe = start(ctx, cl)
			Expect(cat.Status.HasCondition(api.CopyApplianceChecked)).To(BeFalse())
			Expect(cat.Status.Template).To(Equal(artifact))
			Expect(cat.Spec).To(Equal(*spec))
			Expect(cat.Status.BuildPod).To(BeNil())
			outcome(ctx, cl, probe, api.PhaseReleased, true)
			advance(ctx, cl)
			Expect(cat.Status.IsReady()).To(BeTrue())
		},
		Entry("the succeeded template's clone pool changes", api.PhaseReleased, true, func(p *api.Provider) {
			p.Spec.Settings[api.CopyApplianceResourcePool] = "/DC0/host/cluster/Resources/Appliances"
		}),
		Entry("the failed check's private Secret reference changes", api.PhaseDeployFailed, false, func(p *api.Provider) {
			p.Status.CopyApplianceSSHPrivateSecret = "other-private"
		}),
		Entry("the configured appliance image changes", api.PhaseReleased, true, func(_ *api.Provider) {
			Settings.ContainerImage = "quay.io/example/appliance:v2"
		}),
	)

	DescribeTable("keeps the probe until the CAT verdict is persisted and retries cleanup",
		func(ctx SpecContext, phase string, ready bool, want api.CopyApplianceTemplatePhase) {
			statusUnavailable, deleteUnavailable := false, true
			cl := builder.WithObjects(cat).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*api.CopyApplianceTemplate); ok && sub == "status" && statusUnavailable {
						return errors.New("CAT status unavailable")
					}
					return cl.SubResource(sub).Update(ctx, obj, opts...)
				},
				Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*api.CopyAppliance); ok && deleteUnavailable {
						return errors.New("check deletion unavailable")
					}
					return cl.Delete(ctx, obj, opts...)
				},
			}).Build()
			probe := start(ctx, cl)
			outcome(ctx, cl, probe, phase, ready)
			statusUnavailable, deleteUnavailable = true, false
			Expect(advance(ctx, cl).RequeueAfter).To(BeNumerically(">", 0))
			Expect(cat.Status.Phase).To(Equal(api.CopyApplianceTemplatePhaseRunning))
			Expect(probes(ctx, cl)).To(HaveLen(1))

			statusUnavailable, deleteUnavailable = false, true
			Expect(advance(ctx, cl).RequeueAfter).To(BeNumerically(">", 0))
			Expect(cat.Status.Phase).To(Equal(want))
			Expect(advance(ctx, cl).RequeueAfter).To(BeNumerically(">", 0))
			Expect(probes(ctx, cl)).To(HaveLen(1))
			deleteUnavailable = false
			advance(ctx, cl)
			Expect(probes(ctx, cl)).To(BeEmpty())
			Expect(advance(ctx, cl).RequeueAfter).To(Equal(base.LongReQ))
			Expect(cat.Status.Phase).To(Equal(want))
			Expect(probes(ctx, cl)).To(BeEmpty())
		},
		Entry("on success", api.PhaseReleased, true, api.CopyApplianceTemplatePhaseSucceeded),
		Entry("on failure", api.PhaseDeployFailed, false, api.CopyApplianceTemplatePhaseFailed),
	)

	DescribeTable("never settles on a stale in-flight verdict",
		func(ctx SpecContext, change func()) {
			cl := builder.WithObjects(cat).Build()
			probe := start(ctx, cl)
			outcome(ctx, cl, probe, api.PhaseReleased, true)
			change()
			Expect(cl.Status().Update(ctx, cat)).To(Succeed())
			advance(ctx, cl)
			Expect(cat.Status.IsReady()).To(BeFalse())
			Expect(probes(ctx, cl)).To(BeEmpty())
			advance(ctx, cl)
			Expect(cat.Status.IsReady()).To(BeFalse())
			items := probes(ctx, cl)
			Expect(items).To(HaveLen(1))
			Expect(items[0].Status.Phase).To(BeEmpty())
		},
		Entry("previous appliance image", func() { Settings.ContainerImage = "quay.io/example/appliance:v2" }),
		Entry("previous template configuration", func() { cat.Status.Template.ConfigHash = "different-config" }),
	)

	It("publishes validation blockers and retries removal of a probe without resolving its provider", func(ctx SpecContext) {
		deleteUnavailable := false
		cl := builder.WithObjects(cat).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*api.CopyAppliance); ok && deleteUnavailable {
					return errors.New("check deletion unavailable")
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
		probe := start(ctx, cl)
		outcome(ctx, cl, probe, api.PhaseReleased, true)
		cat.Generation++
		cat.Spec.Provider.Name = "missing"
		Expect(cl.Update(ctx, cat)).To(Succeed())
		deleteUnavailable = true
		Expect(advance(ctx, cl).RequeueAfter).To(Equal(base.SlowReQ))
		Expect(cat.Status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		Expect(cat.Status.HasCondition(validation.ProviderNotValid)).To(BeTrue())
		Expect(cat.Status.HasCondition(api.CopyApplianceChecked)).To(BeFalse())
		Expect(probes(ctx, cl)).To(HaveLen(1))

		deleteUnavailable = false
		advance(ctx, cl)
		Expect(probes(ctx, cl)).To(BeEmpty())
		Expect(cat.Status.HasCondition(validation.ProviderNotValid)).To(BeTrue())
		Expect(cat.Status.IsReady()).To(BeFalse())
	})

	It("observes and cleans up a check by its labels and owner, regardless of its name", func(ctx SpecContext) {
		cl := builder.WithObjects(cat).Build()
		probe := start(ctx, cl)
		Expect(cl.Delete(ctx, probe)).To(Succeed())
		probe.Name = "forklift-copy-check-existing"
		probe.UID = "probe-uid"
		probe.ResourceVersion = ""
		Expect(cl.Create(ctx, probe)).To(Succeed())
		outcome(ctx, cl, probe, api.PhaseReleased, true)

		advance(ctx, cl)
		Expect(cat.Status.IsReady()).To(BeTrue())
		Expect(probes(ctx, cl)).To(HaveLen(1))
		advance(ctx, cl)
		Expect(probes(ctx, cl)).To(BeEmpty())
	})

	It("waits for its probe to finalize before deleting the build artifacts", func(ctx SpecContext) {
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{
			Name: "build", Namespace: cat.Namespace, Labels: map[string]string{api.LabelCopyApplianceTemplate: cat.Name},
		}}
		cl := builder.WithObjects(cat, pod).Build()
		probe := start(ctx, cl)
		probe.Finalizers = []string{api.CopyApplianceFinalizer}
		Expect(cl.Update(ctx, probe)).To(Succeed())
		Expect(cl.Delete(ctx, cat)).To(Succeed())
		Expect(advance(ctx, cl).RequeueAfter).To(BeNumerically(">", 0))
		Expect(cat.Finalizers).To(ContainElement(api.CopyApplianceTemplateFinalizer))
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(probe), probe)).To(Succeed())
		Expect(probe.DeletionTimestamp.IsZero()).To(BeFalse())
		probe.Finalizers = nil
		Expect(cl.Update(ctx, probe)).To(Succeed())

		r := Reconciler{Reconciler: base.Reconciler{Client: cl}}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cat)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8serr.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(cat), cat))).To(BeTrue())
		Expect(k8serr.IsNotFound(cl.Get(ctx, client.ObjectKeyFromObject(pod), pod))).To(BeTrue())
	})

	DescribeTable("blocks cross-namespace templates before creating any deployment artifacts", func(ctx SpecContext, stage api.CopyApplianceTemplateStage) {
		cat.Namespace = "other"
		cat.Status.Stage = stage
		cl := builder.WithObjects(cat).Build()
		advance(ctx, cl)
		Expect(cat.Status.Phase).To(Equal(api.CopyApplianceTemplatePhasePending))
		condition := cat.Status.FindCondition(validation.ProviderNotValid)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Message).To(ContainSubstring("same namespace"))
		Expect(cat.Status.IsReady()).To(BeFalse())
		Expect(probes(ctx, cl)).To(BeEmpty())
		pods := &core.PodList{}
		Expect(cl.List(ctx, pods, client.InNamespace(cat.Namespace))).To(Succeed())
		Expect(pods.Items).To(BeEmpty())
		secrets := &core.SecretList{}
		Expect(cl.List(ctx, secrets, client.InNamespace(cat.Namespace))).To(Succeed())
		Expect(secrets.Items).To(BeEmpty())
	}, Entry("before build", api.StageBuildAndUpload), Entry("before verification", api.StageTemplateFinished))

	It("does not adopt a probe from another owner even if it has the expected name and result", func(ctx SpecContext) {
		cl := builder.WithObjects(cat).Build()
		probe := start(ctx, cl)
		probe.OwnerReferences = nil
		Expect(controllerutil.SetControllerReference(provider, probe, cl.Scheme())).To(Succeed())
		Expect(cl.Update(ctx, probe)).To(Succeed())
		outcome(ctx, cl, probe, api.PhaseReleased, true)
		advance(ctx, cl)
		Expect(cat.Status.IsReady()).To(BeFalse())
		Expect(probes(ctx, cl)).To(HaveLen(1))
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(probe), probe)).To(Succeed())
		Expect(meta.IsControlledBy(probe, provider)).To(BeTrue())
	})
})

func serveCheckInventory(resourcesByKey map[string]any) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		resource, found := resourcesByKey[path.Base(req.URL.Path)]
		if !found {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resource)
	}))
	DeferCleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	Expect(err).NotTo(HaveOccurred())
	Settings.Host, Settings.Scheme = host, "http"
	Settings.Inventory.Port, err = strconv.Atoi(port)
	Expect(err).NotTo(HaveOccurred())
	config := path.Join(GinkgoT().TempDir(), "config")
	Expect(os.WriteFile(config, []byte(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: test
`), 0600)).To(Succeed())
	GinkgoT().Setenv("KUBECONFIG", config)
}

func simulateCheckArtifact(ctx SpecContext, cat *api.CopyApplianceTemplate, provider *api.Provider, credentials *core.Secret, inventoryByKey map[string]any) string {
	m := simulator.VPX()
	Expect(m.Create()).To(Succeed())
	DeferCleanup(m.Remove)
	s := m.Service.NewServer()
	DeferCleanup(s.Close)
	gc, err := govmomi.NewClient(ctx, s.URL, true)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = gc.Logout(ctx) }()
	f := find.NewFinder(gc.Client, false)
	dc, err := f.Datacenter(ctx, "DC0")
	Expect(err).NotTo(HaveOccurred())
	f.SetDatacenter(dc)
	vm, err := f.VirtualMachine(ctx, "/DC0/vm/DC0_H0_VM0")
	Expect(err).NotTo(HaveOccurred())
	host, err := vm.HostSystem(ctx)
	Expect(err).NotTo(HaveOccurred())
	ds, err := f.DefaultDatastore(ctx)
	Expect(err).NotTo(HaveOccurred())
	n, err := f.Network(ctx, "/DC0/network/VM Network")
	Expect(err).NotTo(HaveOccurred())
	folders, err := dc.Folders(ctx)
	Expect(err).NotTo(HaveOccurred())
	cat.Spec.TemplateName = "DC0_H0_VM0"
	cat.Spec.Datastore = ds.InventoryPath
	cat.Spec.Network = "/DC0/network/VM Network"
	vc, err := templatevsphere.NewClient(gc)
	Expect(err).NotTo(HaveOccurred())
	Expect(vc.SetAnnotationMap(ctx, vm, map[string]string{
		templatevsphere.DiskHashAnnotation:   version.DiskHash(cat.Spec, "test key"),
		templatevsphere.ConfigHashAnnotation: version.ConfigHash(cat.Spec),
		templatevsphere.PlacementAnnotation:  (templatevsphere.Placement{Datastore: ds.Reference(), Network: n.Reference()}).DiskAndNetwork(),
	})).To(Succeed())
	task, err := vm.PowerOff(ctx)
	Expect(err).NotTo(HaveOccurred())
	Expect(task.Wait(ctx)).To(Succeed())
	Expect(vm.MarkAsTemplate(ctx)).To(Succeed())
	url := *s.URL
	url.User = nil
	provider.Spec.URL = url.String()
	password, _ := s.URL.User.Password()
	credentials.Data = map[string][]byte{"user": []byte(s.URL.User.Username()), "password": []byte(password), "insecureSkipVerify": []byte("true")}

	moref := vm.Reference().Value
	dsID, netID, folderID := ds.Reference().Value, n.Reference().Value, folders.VmFolder.Reference().Value
	hostID := host.Reference().Value
	inventoryByKey[moref] = map[string]any{"id": moref, "parent": map[string]string{"kind": "Folder", "id": folderID}, "host": hostID}
	inventoryByKey[folderID] = map[string]string{"id": folderID, "path": cat.Spec.Folder, "datacenter": "dc-1"}
	inventoryByKey[hostID] = map[string]string{"id": hostID, "cluster": "cluster-1"}
	inventoryByKey["datacenters"] = []map[string]any{{"id": "dc-1", "vms": map[string]string{"id": folderID}}}
	inventoryByKey["datastores"] = []map[string]any{{"id": dsID, "path": cat.Spec.Datastore, "accessible": true}}
	inventoryByKey["networks"] = []map[string]any{{"id": netID, "path": cat.Spec.Network, "variant": model.NetStandard}}
	inventoryByKey["hosts"] = []map[string]any{{"id": hostID, "cluster": "cluster-1",
		"datastores": []map[string]string{{"id": dsID}}, "networks": []map[string]string{{"id": netID}}}}
	inventoryByKey["resourcepools"] = []map[string]any{{"id": "pool-1", "parent": map[string]string{"id": "cluster-1", "kind": model.ClusterKind}}}
	return moref
}
