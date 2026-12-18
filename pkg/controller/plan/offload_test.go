package plan_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/controller/plan"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
)

var _ = Describe("vSphere offload reconciliation", func() {
	It("blocks a Ready legacy CSI map before opening the source Provider Secret", func() {
		GinkgoT().Setenv("POD_NAMESPACE", "protected")
		scheme := runtime.NewScheme()
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		Expect(core.AddToScheme(scheme)).To(Succeed())
		src := &api.Provider{ObjectMeta: meta.ObjectMeta{Name: "vc", Namespace: "protected"}, Spec: api.ProviderSpec{Type: ptr.To(api.VSphere), Secret: core.ObjectReference{Name: "missing", Namespace: "protected"}}}
		dst := &api.Provider{ObjectMeta: meta.ObjectMeta{Name: "host", Namespace: "protected"}, Spec: api.ProviderSpec{Type: ptr.To(api.OpenShift)}}
		storage := &api.StorageMap{ObjectMeta: meta.ObjectMeta{Name: "storage", Namespace: "maps"}}
		storage.Spec.Map = []api.StoragePair{{OffloadPlugin: &api.OffloadPlugin{CsiVolumeImport: &api.CsiVolumeImport{SecretRef: "array"}}}}
		network := &api.NetworkMap{ObjectMeta: meta.ObjectMeta{Name: "net", Namespace: "maps"}}
		ready := libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required}
		src.Status.SetCondition(ready)
		dst.Status.SetCondition(ready)
		storage.Status.SetCondition(ready)
		network.Status.SetCondition(ready)
		p := &api.Plan{ObjectMeta: meta.ObjectMeta{Name: "plan", Namespace: "tenant"}}
		p.Spec.TargetNamespace = "target"
		p.Spec.Map.Storage = core.ObjectReference{Name: "storage", Namespace: "maps"}
		p.Spec.Map.Network = core.ObjectReference{Name: "net", Namespace: "maps"}
		p.Spec.Provider.Source = core.ObjectReference{Name: "vc", Namespace: "protected"}
		p.Spec.Provider.Destination = core.ObjectReference{Name: "host", Namespace: "protected"}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(p).WithObjects(src, dst, storage, network, p).Build()
		r := plan.Reconciler{Reconciler: base.Reconciler{Client: c, EventRecorder: events.NewFakeRecorder(10)}, APIReader: c}
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(p)}
		_, err := r.Reconcile(context.TODO(), req)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(context.TODO(), req.NamespacedName, p)).To(Succeed())
		Expect(p.Status.HasCondition("OffloadNotAuthorized")).To(BeTrue())
		Expect(p.Status.HasCondition(libcnd.Ready)).To(BeFalse())
	})
})
