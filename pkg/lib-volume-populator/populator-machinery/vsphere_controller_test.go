package populator_machinery_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	auth "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	runtimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/session"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/testutil"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	machinery "github.com/kubev2v/forklift/pkg/lib-volume-populator/populator-machinery"
)

type workerTransport func(*http.Request) (*http.Response, error)

// RoundTrip serves synthetic worker metrics and authentication responses.
func (t workerTransport) RoundTrip(req *http.Request) (*http.Response, error) { return t(req) }

var _ = Describe("vSphere work reconciliation", func() {
	var (
		ctx    context.Context
		kube   *fake.Clientset
		c      machinery.VSphereController
		record work.Record
		target *core.PersistentVolumeClaim
		source *api.VSphereXcopyVolumePopulator
		sc     *storage.StorageClass
		cm     *core.ConfigMap
		disk   *core.Secret
	)
	const namespace = "custom-install"

	BeforeEach(func() {
		ctx = context.Background()
		record = work.Record{
			Version: work.Version, Target: types.NamespacedName{Namespace: "tenant", Name: "disk"}, TargetUID: "target", DataSourceUID: "source",
			Plan: work.Reference{Namespace: "plans", Name: "plan", UID: "plan"}, Migration: work.Reference{Namespace: "plans", Name: "migration", UID: "migration"}, StorageMap: work.Reference{UID: "map"},
			Source: work.Reference{Namespace: "admin", UID: "vsphere"}, Destination: work.Reference{UID: "ocp"},
			ProviderSecret: types.NamespacedName{Namespace: "admin", Name: "login"}, ArraySecret: types.NamespacedName{Namespace: "admin", Name: "array"},
			Spec: api.VSphereXcopyVolumePopulatorSpec{
				VmId: "vm-1", VmdkPath: "[ds] vm/$(GOVMOMI_PASSWORD).vmdk",
				StorageVendorProduct: string(api.StorageVendorProductPureFlashArray),
				PriorityClassName:    "migration",
			},
			SourceHost: "host-1", NAA: "source-naa", StorageClass: "fast", StorageClassUID: "class", Driver: "driver.example.org",
			VolumeMode: core.PersistentVolumeBlock, AccessMode: core.ReadWriteOnce, Capacity: 1 << 30, CloneMethod: api.ESXiCloneMethodVIB,
		}
		target = &core.PersistentVolumeClaim{
			ObjectMeta: meta.ObjectMeta{
				Name: "disk", Namespace: "tenant", UID: "target",
				Labels:      map[string]string{"volume.csi.k8s.io/affinity-source-naa": "untrusted"},
				Annotations: map[string]string{machinery.AnnPopulatorServiceAccount: "other"},
			},
			Spec: core.PersistentVolumeClaimSpec{
				StorageClassName: ptr.To("fast"), VolumeMode: ptr.To(core.PersistentVolumeBlock), AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
				DataSourceRef: &core.TypedObjectReference{Name: "disk", APIGroup: ptr.To(api.SchemeGroupVersion.Group), Kind: api.VSphereXcopyVolumePopulatorKind},
				Resources:     core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		source = &api.VSphereXcopyVolumePopulator{
			ObjectMeta: meta.ObjectMeta{
				Name: "disk", Namespace: "tenant", UID: "source",
				Labels:          map[string]string{api.LabelSourceHost: "other"},
				OwnerReferences: []meta.OwnerReference{{APIVersion: "v1", Kind: "PersistentVolumeClaim", Name: "disk", UID: "target"}},
			},
			Spec: record.Spec,
		}
		sc = &storage.StorageClass{ObjectMeta: meta.ObjectMeta{Name: "fast", UID: "class"}, Provisioner: "driver.example.org"}
		disk = &core.Secret{
			ObjectMeta: meta.ObjectMeta{
				Name: "offload-credentials-target", Namespace: namespace, UID: "credentials",
				OwnerReferences: []meta.OwnerReference{{
					APIVersion: "v1", Kind: "ConfigMap", Name: "offload-work-target", UID: "job", Controller: ptr.To(true),
				}},
			},
			Data: map[string][]byte{"ESXI_CLONE_METHOD": []byte("vib")},
		}
	})
	install := func() {
		metadata := func(ns, name string) meta.ObjectMeta {
			return meta.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(name), Generation: 1}
		}
		src := &api.Provider{ObjectMeta: metadata("admin", "vsphere"), Spec: api.ProviderSpec{Type: ptr.To(api.VSphere), Secret: core.ObjectReference{Namespace: "admin", Name: "login"}}}
		dst := &api.Provider{ObjectMeta: metadata("admin", "ocp"), Spec: api.ProviderSpec{Type: ptr.To(api.OpenShift)}}
		plan := &api.Plan{ObjectMeta: metadata("plans", "plan")}
		plan.Spec.Provider.Source = core.ObjectReference{Namespace: src.Namespace, Name: src.Name}
		plan.Spec.Provider.Destination = core.ObjectReference{Namespace: dst.Namespace, Name: dst.Name}
		plan.Spec.TargetNamespace = "tenant"
		plan.Spec.Map.Storage = core.ObjectReference{Namespace: "plans", Name: "map"}
		plan.Spec.Map.Network = core.ObjectReference{Namespace: "plans", Name: "network"}
		sm := &api.StorageMap{ObjectMeta: metadata("plans", "map")}
		sm.Spec.Provider = plan.Spec.Provider
		vendor := api.StorageVendorProduct(record.Spec.StorageVendorProduct)
		plugin := &api.OffloadPlugin{VSphereXcopyPluginConfig: &api.VSphereXcopyPluginConfig{SecretRef: "array", StorageVendorProduct: vendor}}
		if record.VolumeMode == core.PersistentVolumeFilesystem {
			plugin = &api.OffloadPlugin{VSphereNfsCopyPluginConfig: &api.VSphereNfsCopyPluginConfig{SecretRef: "array", StorageVendorProduct: vendor}}
		}
		sm.Spec.Map = []api.StoragePair{{Destination: api.DestinationStorage{StorageClass: "fast"}, OffloadPlugin: plugin}}
		network := &api.NetworkMap{ObjectMeta: metadata("plans", "network")}
		network.Spec.Provider = plan.Spec.Provider
		migration := &api.Migration{ObjectMeta: metadata("plans", "migration")}
		migration.Spec.Plan = core.ObjectReference{Namespace: "plans", Name: "plan"}
		record.Plan, record.Migration, record.StorageMap = work.Ref(plan), work.Ref(migration), work.Ref(sm)
		record.Source, record.Destination = work.Ref(src), work.Ref(dst)
		var err error
		cm, err = record.Build(namespace)
		Expect(err).NotTo(HaveOccurred())
		cm.UID = "job"
		cm.ResourceVersion = "1"
		GinkgoT().Setenv("POD_NAMESPACE", namespace)
		scheme := runtime.NewScheme()
		Expect(kubescheme.AddToScheme(scheme)).To(Succeed())
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		pool := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "custom-locks", Labels: map[string]string{"forklift.konveyor.io/rescan-for": namespace}}}
		kube = fake.NewSimpleClientset(target, sc, cm, disk, pool)
		kube.PrependReactor("create", "persistentvolumeclaims", func(a k8stesting.Action) (bool, runtime.Object, error) {
			claim := a.(k8stesting.CreateAction).GetObject().(*core.PersistentVolumeClaim)
			if claim.UID == "" {
				claim.UID = "prime"
			}
			return false, nil, nil
		})
		kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			a.(k8stesting.CreateAction).GetObject().(*core.Pod).UID = "worker"
			return false, nil, nil
		})
		c = machinery.VSphereController{
			Client: kube,
			Sources: runtimefake.NewClientBuilder().WithScheme(scheme).WithObjects(append(testutil.Install(namespace), source, src, dst, network,
				&core.Secret{ObjectMeta: metadata("admin", "array")}, &core.Secret{ObjectMeta: metadata("admin", "login")})...).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if sar, ok := obj.(*auth.SubjectAccessReview); ok {
						sar.Status.Allowed = true
						return nil
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build(),
			Namespace: namespace, Image: testutil.WorkerImage, LeaseNamespace: "custom-locks", LeaseDuration: "20", MaxInFlight: 1,
		}
		Expect(testutil.Approve(c.Sources, sm, "editor")).To(Succeed())
		Expect(testutil.Approve(c.Sources, plan, "author")).To(Succeed())
		Expect(testutil.Approve(c.Sources, migration, "starter")).To(Succeed())
	}
	changeMap := func() {
		sm := &api.StorageMap{}
		Expect(c.Sources.Get(ctx, types.NamespacedName{Namespace: "plans", Name: "map"}, sm)).To(Succeed())
		sm.Generation++
		Expect(c.Sources.Update(ctx, sm)).To(Succeed())
	}
	It("blocks provisioning after a registered map changes", func() {
		install()
		changeMap()
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	})
	It("creates the protected prime from work and waits for binding", func() {
		install()
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		prime, err := kube.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "prime-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.IsControlledBy(prime, cm)).To(BeTrue())
		Expect(prime.Labels).To(HaveKeyWithValue("volume.csi.k8s.io/affinity-source-naa", "source-naa"))
		Expect(prime.Annotations).To(BeEmpty())
		Expect(prime.Spec.DataSourceRef).To(BeNil())
		Expect(prime.Spec.Resources.Requests.Storage().Value()).To(Equal(int64(1 << 30)))
		pods, err := kube.CoreV1().Pods("").List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})
	DescribeTable("does not provision for stale or unapproved inputs", func(change func()) {
		change()
		install()
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	},
		Entry("changed target", func() { target.UID = "other" }),
		Entry("bound target", func() { target.Spec.VolumeName = "taken" }),
		Entry("larger request", func() { target.Spec.Resources.Requests[core.ResourceStorage] = resource.MustParse("2Gi") }),
		Entry("replaced data source", func() { source.UID = "other" }),
		Entry("changed vendor", func() { source.Spec.StorageVendorProduct = "other" }),
		Entry("public Secret name", func() { source.Spec.SecretName = "other" }),
		Entry("replaced StorageClass", func() { sc.UID = "other" }),
		Entry("foreign credential", func() { disk.OwnerReferences[0].UID = "other" }),
	)
	bindPrime := func() {
		claims := kube.CoreV1().PersistentVolumeClaims(namespace)
		prime, err := claims.Get(ctx, "prime-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		prime.UID = "prime"
		prime.Spec.VolumeName = "disk-pv"
		prime.Status.Phase = core.ClaimBound
		_, err = claims.Update(ctx, prime, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = kube.CoreV1().PersistentVolumes().Create(ctx, &core.PersistentVolume{
			ObjectMeta: meta.ObjectMeta{Name: "disk-pv", UID: "volume", ResourceVersion: "11"},
			Spec: core.PersistentVolumeSpec{StorageClassName: "fast", VolumeMode: prime.Spec.VolumeMode,
				ClaimRef:               &core.ObjectReference{Namespace: namespace, Name: prime.Name, UID: "prime"},
				PersistentVolumeSource: core.PersistentVolumeSource{CSI: &core.CSIPersistentVolumeSource{Driver: "driver.example.org", VolumeHandle: "verified-handle"}},
			},
			Status: core.PersistentVolumeStatus{Phase: core.VolumeBound},
		}, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	bind := func() {
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		bindPrime()
	}
	liveWork := func() *core.ConfigMap {
		live, err := kube.CoreV1().ConfigMaps(namespace).Get(ctx, cm.Name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return live
	}
	finishWorker := func(phase core.PodPhase) {
		pods := kube.CoreV1().Pods(namespace)
		pod, err := pods.Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		pod.Status.Phase = phase
		_, err = pods.UpdateStatus(ctx, pod, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	pv := func() *core.PersistentVolume {
		volume, err := kube.CoreV1().PersistentVolumes().Get(ctx, "disk-pv", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return volume
	}
	reconcile := func() {
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
	}
	It("hands off once after recording success and waits for binding and prime release before cleanup", func() {
		install()
		bind()
		reconcile()
		finishWorker(core.PodSucceeded)
		reconcile()
		Expect(liveWork().Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-copy-result", "Succeeded"))
		// Losing the terminal pod now cannot cause a second array operation.
		Expect(kube.CoreV1().Pods(namespace).Delete(ctx, "populate-target", meta.DeleteOptions{})).To(Succeed())
		c.Paused = true
		reconcile()
		Expect(pv().Spec.ClaimRef).To(Equal(&core.ObjectReference{Namespace: "tenant", Name: "disk", UID: "target"}))
		reconcile()
		claims := kube.CoreV1().PersistentVolumeClaims(namespace)
		prime, err := claims.Get(ctx, "prime-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		target.Spec.VolumeName = "disk-pv"
		target.Status.Phase = core.ClaimBound
		target.Annotations["cdi.kubevirt.io/storage.checkpoint.current"] = "checkpoint"
		_, err = kube.CoreV1().PersistentVolumeClaims("tenant").Update(ctx, target, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		reconcile()
		Expect(liveWork().Annotations).NotTo(HaveKey("forklift.konveyor.io/offload-result"))
		prime.Status.Phase = core.ClaimLost
		_, err = claims.UpdateStatus(ctx, prime, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		for range 4 {
			reconcile()
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-result", "Succeeded"))
		list, err := claims.List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(BeEmpty())
		secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secrets.Items).To(BeEmpty())
		live, err := kube.CoreV1().PersistentVolumeClaims("tenant").Get(ctx, target.Name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Annotations).To(HaveKeyWithValue("cdi.kubevirt.io/storage.checkpoint.current", "checkpoint"))
		Expect(pv().Spec.ClaimRef.UID).To(Equal(target.UID))
	})
	It("never schedules a worker canceled during creation and cleans only that disk while paused", func() {
		install()
		bind()
		other := disk.DeepCopy()
		other.Name = "offload-credentials-other"
		other.UID = "other-secret"
		other.OwnerReferences[0].UID = "other-job"
		_, err := kube.CoreV1().Secrets(namespace).Create(ctx, other, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			pod := a.(k8stesting.CreateAction).GetObject().(*core.Pod)
			Expect(pod.Spec.SchedulingGates).NotTo(BeEmpty())
			resource := core.SchemeGroupVersion.WithResource("configmaps")
			obj, err := kube.Tracker().Get(resource, namespace, cm.Name)
			Expect(err).NotTo(HaveOccurred())
			live := obj.(*core.ConfigMap)
			live.Annotations["forklift.konveyor.io/offload-cancel"] = "true"
			live.ResourceVersion = "2"
			Expect(kube.Tracker().Update(resource, live, namespace)).To(Succeed())
			return false, nil, nil
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		pod, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.SchedulingGates).NotTo(BeEmpty())
		c.Paused = true
		for range 7 {
			reconcile()
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-cleaned", "true"))
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
		secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secrets.Items).To(HaveLen(1))
		Expect(secrets.Items[0].UID).To(Equal(other.UID))
		Expect(pv().Spec.ClaimRef.UID).To(Equal(types.UID("prime")))
	})
	It("preserves a bound prime when cancellation arrives during an unobserved worker loss", func() {
		install()
		bind()
		reconcile()
		Expect(kube.CoreV1().Pods(namespace).Delete(ctx, "populate-target", meta.DeleteOptions{})).To(Succeed())
		Expect(c.Sources.Delete(ctx, &api.Migration{ObjectMeta: meta.ObjectMeta{Namespace: "plans", Name: "migration"}})).To(Succeed())
		restarted := c
		restarted.Paused = true
		for range 8 {
			_ = restarted.Reconcile(ctx, cm.Name)
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnResult, work.Recovery))
		_, err := kube.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "prime-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = kube.CoreV1().Secrets(namespace).Get(ctx, disk.Name, meta.GetOptions{})
		Expect(k8serr.IsNotFound(err)).To(BeTrue())
	})
	DescribeTable("reports recovery without replay or handing a different claim the copy", func(mode string) {
		install()
		bind()
		reconcile()
		if mode == "loss" {
			Expect(kube.CoreV1().Pods(namespace).Delete(ctx, "populate-target", meta.DeleteOptions{})).To(Succeed())
		} else {
			finishWorker(core.PodSucceeded)
			reconcile()
			switch mode {
			case "replacement":
				claims := kube.CoreV1().PersistentVolumeClaims("tenant")
				Expect(claims.Delete(ctx, target.Name, meta.DeleteOptions{})).To(Succeed())
				target.UID = "replacement"
				_, err := claims.Create(ctx, target, meta.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
			case "prime":
				claims := kube.CoreV1().PersistentVolumeClaims(namespace)
				prime, err := claims.Get(ctx, "prime-target", meta.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(claims.Delete(ctx, prime.Name, meta.DeleteOptions{})).To(Succeed())
				prime.UID = "replaced-prime"
				prime.ResourceVersion = ""
				_, err = claims.Create(ctx, prime, meta.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
			case "conflict":
				volume := pv()
				volume.Spec.ClaimRef = &core.ObjectReference{Namespace: "tenant", Name: "disk", UID: "other"}
				_, err := kube.CoreV1().PersistentVolumes().Update(ctx, volume, meta.UpdateOptions{})
				Expect(err).NotTo(HaveOccurred())
			case "source":
				Expect(c.Sources.Delete(ctx, source)).To(Succeed())
			}
		}
		before := pv().Spec.ClaimRef
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		for range 5 {
			_ = c.Reconcile(ctx, cm.Name)
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-result", "RecoveryRequired"))
		Expect(pv().Spec.ClaimRef).To(Equal(before))
		secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secrets.Items).To(BeEmpty())
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
		_, err = kube.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "prime-target", meta.GetOptions{})
		if mode == "loss" || mode == "conflict" || mode == "prime" {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
		}
	},
		Entry("unknown worker outcome", "loss"),
		Entry("same name target replacement", "replacement"),
		Entry("conflicting binding", "conflict"),
		Entry("prime replacement", "prime"),
		Entry("data source deletion after copy", "source"),
	)
	It("retries a finalizer conflict without overriding unrelated finalizers", func() {
		install()
		maps := kube.CoreV1().ConfigMaps(namespace)
		now := meta.Now()
		cm.DeletionTimestamp = &now
		cm.Annotations = map[string]string{work.AnnResult: work.Canceled, work.AnnCleaned: "true"}
		_, err := maps.Update(ctx, cm, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		conflict := true
		kube.PrependReactor("patch", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if !conflict {
				return false, nil, nil
			}
			conflict = false
			patch := action.(k8stesting.PatchAction)
			Expect(string(patch.GetPatch())).To(MatchJSON(`{"metadata":{"resourceVersion":"1","finalizers":null}}`))
			live := cm.DeepCopy()
			live.ResourceVersion = "2"
			live.Finalizers = append(live.Finalizers, "example.org/keep")
			Expect(kube.Tracker().Update(action.GetResource(), live, namespace)).To(Succeed())
			return true, nil, k8serr.NewConflict(core.Resource("configmaps"), cm.Name, io.ErrUnexpectedEOF)
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		reconcile()
		Expect(liveWork().Finalizers).To(Equal([]string{"example.org/keep"}))
	})
	DescribeTable("recovers owner cleanup from a protected relist with dispatch paused", func(event string) {
		install()
		bind()
		reconcile()
		c.Paused = true
		cms := kube.CoreV1().ConfigMaps(namespace)
		switch event {
		case "archive":
			plan := &api.Plan{}
			Expect(c.Sources.Get(ctx, types.NamespacedName{Namespace: "plans", Name: "plan"}, plan)).To(Succeed())
			plan.Spec.Archived = true
			Expect(c.Sources.Update(ctx, plan)).To(Succeed())
		case "delete":
			Expect(c.Sources.Delete(ctx, &api.Migration{ObjectMeta: meta.ObjectMeta{Namespace: "plans", Name: "migration"}})).To(Succeed())
		case "namespace":
			Expect(kube.CoreV1().PersistentVolumeClaims("tenant").Delete(ctx, "disk", meta.DeleteOptions{})).To(Succeed())
			Expect(c.Sources.Delete(ctx, source)).To(Succeed())
		case "work":
			live := liveWork()
			now := meta.Now()
			live.DeletionTimestamp = &now
			_, err := cms.Update(ctx, live, meta.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		for range 10 {
			_ = c.Reconcile(ctx, cm.Name)
		}
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
		secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secrets.Items).To(BeEmpty())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
		if event == "namespace" {
			Expect(liveWork().Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-cleaned", "true"))
		} else {
			list, err := cms.List(ctx, meta.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			for _, item := range list.Items {
				Expect(item.Finalizers).NotTo(ContainElement(work.Finalizer))
			}
		}
	}, Entry("archived Plan", "archive"), Entry("Migration removed", "delete"), Entry("target namespace gone", "namespace"), Entry("work deletion requested", "work"))
	It("reports bounded worker progress and failure without accepting public success or exposing error text", func() {
		source.Status.Result = "success"
		source.Status.Progress = "100"
		install()
		bind()
		reconcile()
		pods := kube.CoreV1().Pods(namespace)
		pod, err := pods.Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.SchedulingGates).To(BeEmpty())
		pod.Status = core.PodStatus{Phase: core.PodRunning, PodIP: "192.0.2.42", Message: "synthetic-private"}
		_, err = pods.UpdateStatus(ctx, pod, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		c.MetricsClient = &http.Client{Transport: workerTransport(func(req *http.Request) (*http.Response, error) {
			body := `vsphere_xcopy_volume_populator_progress{owner_uid="other"} 100
vsphere_xcopy_volume_populator_progress{owner_uid="target"} 45
vsphere_xcopy_volume_populator_vib_version{owner_uid="target",version="0.3.3"} 1
vsphere_xcopy_volume_populator_vib_version{owner_uid="target",version="synthetic-private"} 1
vsphere_xcopy_volume_populator_copy_duration_seconds{owner_uid="target",result="success",storage_protocol="synthetic-private"} 12
`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		reconcile()
		public := &api.VSphereXcopyVolumePopulator{}
		Expect(c.Sources.Get(ctx, record.Target, public)).To(Succeed())
		Expect(public.Status.Progress).To(Equal("45"))
		Expect(public.Status.Result).To(BeEmpty())
		Expect(public.Status.StorageProtocol).To(BeEmpty())
		Expect(public.Status.VibVersion).To(Equal("0.3.3"))
		Expect(pv().Spec.ClaimRef.UID).To(Equal(types.UID("prime")))
		finishWorker(core.PodFailed)
		for range 6 {
			reconcile()
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-result", "Failed"))
		Expect(c.Sources.Get(ctx, record.Target, public)).To(Succeed())
		Expect(public.Status.Result).To(Equal("failure"))
		Expect(public.Status.Progress).To(Equal("45"))
		Expect(pv().Spec.ClaimRef.UID).To(Equal(types.UID("prime")))
	})
	It("retains terminal diagnostics only until the deadline and removes their disk credential", func() {
		install()
		live := liveWork()
		live.Annotations = map[string]string{"forklift.konveyor.io/offload-retain": "true"}
		cms := kube.CoreV1().ConfigMaps(namespace)
		_, err := cms.Update(ctx, live, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		bind()
		reconcile()
		finishWorker(core.PodFailed)
		for range 6 {
			reconcile()
		}
		pods := kube.CoreV1().Pods(namespace)
		retained, err := pods.Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(retained.Status.Phase).To(Equal(core.PodFailed))
		secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secrets.Items).To(BeEmpty())
		live = liveWork()
		Expect(live.Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-cleaned", "true"))
		Expect(live.Annotations).To(HaveKey("forklift.konveyor.io/offload-retain-until"))
		live.Annotations["forklift.konveyor.io/offload-retain-until"] = "2020-01-01T00:00:00Z"
		_, err = cms.Update(ctx, live, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		reconcile()
		list, err := pods.List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(BeEmpty())
	})
	It("retires a partially registered disk only when the Migration has ended", func() {
		install()
		record.TargetUID = ""
		record.DataSourceUID = ""
		data, err := json.Marshal(record)
		Expect(err).NotTo(HaveOccurred())
		key := "offload-disk-" + "f0794da8e6e5845c61ff20e99bc57f0d"
		maps := kube.CoreV1().ConfigMaps(namespace)
		assoc := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: key, Namespace: namespace, UID: "partial"}, Data: map[string]string{"disk": string(data)}}
		_, err = maps.Create(ctx, assoc, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		c.Paused = true
		Expect(c.Reconcile(ctx, key)).To(Succeed())
		_, err = maps.Get(ctx, key, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Sources.Delete(ctx, &api.Migration{ObjectMeta: meta.ObjectMeta{Namespace: "plans", Name: "migration"}})).To(Succeed())
		Expect(c.Reconcile(ctx, key)).To(Succeed())
		_, err = maps.Get(ctx, key, meta.GetOptions{})
		Expect(err).To(HaveOccurred())
	})
	It("waits for the original target binding on cancellation after the PV switch", func() {
		install()
		bind()
		reconcile()
		finishWorker(core.PodSucceeded)
		reconcile()
		reconcile()
		Expect(pv().Spec.ClaimRef.UID).To(Equal(target.UID))
		live := liveWork()
		live.Annotations[work.AnnCancel] = "true"
		_, err := kube.CoreV1().ConfigMaps(namespace).Update(ctx, live, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		claims := kube.CoreV1().PersistentVolumeClaims(namespace)
		prime, err := claims.Get(ctx, "prime-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		prime.Status.Phase = core.ClaimLost
		_, err = claims.UpdateStatus(ctx, prime, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		for range 4 {
			reconcile()
		}
		Expect(liveWork().Annotations).NotTo(HaveKey(work.AnnCleaned))
		target.Spec.VolumeName = "disk-pv"
		target.Status.Phase = core.ClaimBound
		_, err = kube.CoreV1().PersistentVolumeClaims("tenant").Update(ctx, target, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		for range 4 {
			reconcile()
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnCleaned, "true"))
		Expect(pv().Spec.ClaimRef.UID).To(Equal(target.UID))
	})
	It("requires recovery and releases a lost prime if target deletion reclaimed the volume", func() {
		install()
		bind()
		reconcile()
		finishWorker(core.PodSucceeded)
		reconcile()
		reconcile()
		Expect(pv().Spec.ClaimRef.UID).To(Equal(target.UID))
		Expect(kube.CoreV1().PersistentVolumeClaims("tenant").Delete(ctx, "disk", meta.DeleteOptions{})).To(Succeed())
		Expect(kube.CoreV1().PersistentVolumes().Delete(ctx, "disk-pv", meta.DeleteOptions{})).To(Succeed())
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnResult, work.Recovery))
		claims := kube.CoreV1().PersistentVolumeClaims(namespace)
		prime, err := claims.Get(ctx, "prime-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		prime.Status.Phase = core.ClaimLost
		_, err = claims.UpdateStatus(ctx, prime, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		for range 4 {
			reconcile()
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnCleaned, "true"))
	})
	It("revalidates the prime binding after a gate release was interrupted", func() {
		install()
		bind()
		block := true
		kube.PrependReactor("update", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			if block {
				return true, nil, io.ErrUnexpectedEOF
			}
			return false, nil, nil
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		block = false
		volume := pv()
		volume.Spec.ClaimRef.UID = "other"
		_, err := kube.CoreV1().PersistentVolumes().Update(ctx, volume, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		pod, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.SchedulingGates).NotTo(BeEmpty())
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnResult, work.Recovery))
	})
	It("fails a definitively rejected gated launch without leaving the disk credential or prime", func() {
		install()
		bind()
		kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serr.NewForbidden(core.Resource("pods"), "populate-target", io.ErrUnexpectedEOF)
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		for range 5 {
			reconcile()
		}
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnResult, work.Failed))
		Expect(liveWork().Annotations).To(HaveKeyWithValue(work.AnnCleaned, "true"))
		secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secrets.Items).To(BeEmpty())
	})
	It("launches XCOPY on the registered host once with approved inputs and UID 107", func() {
		install()
		bind()
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		pods, err := kube.CoreV1().Pods("").List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(HaveLen(1))
		pod := &pods.Items[0]
		Expect(meta.IsControlledBy(pod, cm)).To(BeTrue())
		Expect(pod.Name).To(Equal("populate-target"))
		Expect(pod.Namespace).To(Equal(namespace))
		Expect(pod.Labels).To(HaveKeyWithValue(api.LabelSourceHost, "host-1"))
		Expect(pod.Spec.ServiceAccountName).To(Equal("forklift-populator"))
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeTrue())
		Expect(pod.Spec.PriorityClassName).To(Equal("migration"))
		Expect(pod.Spec.RestartPolicy).To(Equal(core.RestartPolicyNever))
		Expect(pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal("prime-target"))
		worker := pod.Spec.Containers[0]
		Expect(*worker.SecurityContext.RunAsUser).To(Equal(int64(107)))
		Expect(*worker.SecurityContext.AllowPrivilegeEscalation).To(BeFalse())
		Expect(worker.Image).To(Equal(testutil.WorkerImage))
		Expect(worker.VolumeDevices[0].DevicePath).To(Equal("/dev/block"))
		Expect(worker.Args).To(ContainElements(
			"--source-vmdk=[ds] vm/$$(GOVMOMI_PASSWORD).vmdk",
			"--migration-host=host-1", "--owner-uid=target", HavePrefix("--target-volume="),
		))
		Expect(worker.EnvFrom[0].SecretRef.Name).To(Equal("offload-credentials-target"))
		Expect(worker.Env).To(ContainElements(
			core.EnvVar{Name: "HOST_LEASE_NAMESPACE", Value: "custom-locks"},
			core.EnvVar{Name: "HOST_LEASE_DURATION_SECONDS", Value: "20"},
		))
	})
	DescribeTable("runs direct block copies without a Lease token", func(method string) {
		record.CloneMethod = method
		delete(disk.Data, "ESXI_CLONE_METHOD")
		install()
		bind()
		reconcile()
		worker, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(*worker.Spec.AutomountServiceAccountToken).To(BeFalse())
		container := worker.Spec.Containers[0]
		Expect(container.VolumeDevices).To(HaveLen(1))
		for _, env := range container.Env {
			Expect(env.Name).NotTo(HavePrefix("HOST_LEASE_"))
		}
		Expect(container.Args).To(ContainElement("--copy-method=" + method))
		Expect(container.Args).NotTo(ContainElement(HavePrefix("--migration-host=")))
	}, Entry("RDM", "rdm"), Entry("VVol", "vvol"))
	It("schedules a delayed NFS worker on the approved node without an API token", func() {
		record.Spec.PriorityClassName = ""
		source.Spec = record.Spec
		record.VolumeMode = core.PersistentVolumeFilesystem
		record.CloneMethod = ""
		delete(disk.Data, "ESXI_CLONE_METHOD")
		target.Spec.VolumeMode = ptr.To(core.PersistentVolumeFilesystem)
		target.Annotations["volume.kubernetes.io/selected-node"] = "node-1"
		sc.VolumeBindingMode = ptr.To(storage.VolumeBindingWaitForFirstConsumer)
		install()
		_, err := kube.CoreV1().Nodes().Create(ctx, &core.Node{ObjectMeta: meta.ObjectMeta{Name: "node-1"}}, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		bind()
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		pod, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(*pod.Spec.AutomountServiceAccountToken).To(BeFalse())
		Expect(pod.Spec.ServiceAccountName).To(Equal("forklift-populator"))
		Expect(pod.Spec.NodeName).To(BeEmpty())
		Expect(pod.Spec.PriorityClassName).To(BeEmpty())
		terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		Expect(terms[0].MatchFields[0].Values).To(Equal([]string{"node-1"}))
		worker := pod.Spec.Containers[0]
		Expect(worker.VolumeMounts[0].MountPath).To(Equal("/mnt/"))
		Expect(worker.VolumeDevices).To(BeEmpty())
		Expect(worker.Args).NotTo(ContainElement(HavePrefix("--migration-host=")))
		for _, env := range worker.Env {
			Expect(env.Name).NotTo(HavePrefix("HOST_LEASE_"))
		}
	})
	It("keeps the launch identity after restart and never replaces a missing worker", func() {
		install()
		bind()
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		persisted, err := kube.CoreV1().ConfigMaps(namespace).Get(ctx, cm.Name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(persisted.Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-worker-uid", "worker"))
		Expect(persisted.Annotations).To(HaveKeyWithValue("forklift.konveyor.io/offload-pv-uid", "volume"))
		Expect(kube.CoreV1().Pods(namespace).Delete(ctx, "populate-target", meta.DeleteOptions{})).To(Succeed())
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})
	It("throttles on the dedicated host across migrations using only protected workers", func() {
		record.Spec.MigrationHost = "host-2"
		source.Spec = record.Spec
		install()
		busy := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Name: "populate-other", Namespace: namespace, Labels: map[string]string{api.LabelSourceHost: "host-2"},
				OwnerReferences: []meta.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "offload-work-other", UID: "other", Controller: ptr.To(true)}},
			},
			Spec: core.PodSpec{ServiceAccountName: "forklift-populator"}, Status: core.PodStatus{Phase: core.PodPending},
		}
		_, err := kube.CoreV1().Pods(namespace).Create(ctx, busy, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
		Expect(kube.CoreV1().Pods(namespace).Delete(ctx, busy.Name, meta.DeleteOptions{})).To(Succeed())
		busy.Namespace = "tenant"
		_, err = kube.CoreV1().Pods("tenant").Create(ctx, busy, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		bind()
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		pod, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.Containers[0].Args).To(ContainElement("--migration-host=host-2"))
		Expect(pod.Labels).To(HaveKeyWithValue(api.LabelSourceHost, "host-2"))
	})
	DescribeTable("requires a dedicated host Lease namespace", func(leaseNamespace string) {
		install()
		c.LeaseNamespace = leaseNamespace
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	},
		Entry("unset", ""), Entry("installation", namespace), Entry("target", "tenant"),
		Entry("reserved", "kube-system"), Entry("legacy", "openshift-mtv"), Entry("malformed", "Invalid.Namespace"),
	)
	It("recovers work on restart and handles PVC and PV events independently of public data source events", func() {
		install()
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- c.Run(runCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done, "5s").Should(Receive(BeNil()))
		})
		claims := kube.CoreV1().PersistentVolumeClaims(namespace)
		Eventually(func() error {
			_, err := claims.Get(ctx, "prime-target", meta.GetOptions{})
			return err
		}, "2s").Should(Succeed())
		bindPrime()
		Eventually(func() error {
			_, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
			return err
		}, "2s").Should(Succeed())
	})
	It("does not start FlashSystem without the dedicated session manager", func() {
		record.Spec.StorageVendorProduct = string(api.StorageVendorProductFlashSystem)
		source.Spec = record.Spec
		install()
		bind()
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})
	It("allows another VM to continue after an admitted Migration lifecycle edit", func() {
		install()
		bind()
		migration := &api.Migration{}
		key := types.NamespacedName{Namespace: "plans", Name: "migration"}
		Expect(c.Sources.Get(ctx, key, migration)).To(Succeed())
		// Submit the new revision through both admission handlers.
		Expect(c.Sources.Delete(ctx, migration)).To(Succeed())
		migration.ResourceVersion = ""
		migration.Generation++
		migration.Spec.Cancel = []ref.Ref{{ID: "other-vm"}}
		Expect(testutil.Approve(c.Sources, migration, "starter")).To(Succeed())
		reconcile()
		worker, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(worker.Spec.SchedulingGates).To(BeEmpty())
	})
	It("keeps the Pod gated if the StorageMap changes during worker creation", func() {
		install()
		bind()
		kube.PrependReactor("create", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			changeMap()
			return false, nil, nil
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		worker, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(worker.Spec.SchedulingGates).To(HaveLen(1))
	})
	It("accepts administrator replacement at the approved array reference before scheduling", func() {
		install()
		bind()
		replacement := &core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "admin", Name: "array", UID: "replacement"}}
		Expect(c.Sources.Delete(ctx, replacement)).To(Succeed())
		Expect(c.Sources.Create(ctx, replacement)).To(Succeed())
		reconcile()
		worker, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(worker.Spec.SchedulingGates).To(BeEmpty())
	})
	It("leaves an admitted worker gated if its image changed", func() {
		install()
		bind()
		kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			pod := a.(k8stesting.CreateAction).GetObject().(*core.Pod)
			pod.Spec.Containers[0].Image = "test.invalid/worker:other"
			return false, nil, nil
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		worker, err := kube.CoreV1().Pods(namespace).Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(worker.Spec.SchedulingGates).To(HaveLen(1))
	})
	It("blocks a populator still running with a different worker image", func() {
		install()
		c.Image = "fixture.invalid/worker:old"
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	})
	It("keeps protected provisioning paused before cutover", func() {
		install()
		c.Paused = true
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	})
	It("rechecks installation admission and the release switch before provisioning", func() {
		install()
		Expect(c.Sources.Delete(ctx, &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: "forklift-offload-release", Namespace: namespace}})).To(Succeed())
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	})
	It("refuses an existing rescan namespace belonging to another installation", func() {
		install()
		other := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "unrelated", Labels: map[string]string{"forklift.konveyor.io/rescan-for": "different-install"}}}
		_, err := kube.CoreV1().Namespaces().Create(ctx, other, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		c.LeaseNamespace = other.Name
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		claims, err := kube.CoreV1().PersistentVolumeClaims(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.Items).To(BeEmpty())
	})
	It("rechecks the public data source after resolving the PV and before launch", func() {
		install()
		bind()
		kube.PrependReactor("get", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
			live := &api.VSphereXcopyVolumePopulator{}
			Expect(c.Sources.Get(ctx, record.Target, live)).To(Succeed())
			live.Spec.PriorityClassName = "changed"
			Expect(c.Sources.Update(ctx, live)).To(Succeed())
			return false, nil, nil
		})
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		pods, err := kube.CoreV1().Pods(namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	})
	It("mounts one FlashSystem session, refreshes on rejection and stops a stale worker", func() {
		record.Spec.StorageVendorProduct = string(api.StorageVendorProductFlashSystem)
		source.Spec = record.Spec
		disk.Data["STORAGE_HOSTNAME"] = []byte("array.example")
		install()
		array := &core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: "admin", Name: "array", UID: "original", ResourceVersion: "1"},
			Data: map[string][]byte{"STORAGE_HOSTNAME": []byte("array.example"), "STORAGE_USERNAME": []byte("account"), "STORAGE_PASSWORD": []byte("synthetic")}}
		_, err := kube.CoreV1().Secrets("admin").Create(ctx, array, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		manager := session.New(kube, namespace)
		response := func(body string) *http.Response {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
		}
		manager.Transport = workerTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/auth") {
				return response("{\"token\":\"fixture\"}"), nil
			}
			return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
		})
		c.Sessions = manager
		c.MetricsClient = &http.Client{Transport: workerTransport(func(req *http.Request) (*http.Response, error) {
			Expect(req.URL.String()).To(Equal("https://192.0.2.42:8443/metrics"))
			return response("vsphere_xcopy_flashsystem_rejected_generation 1\n"), nil
		})}
		bind()
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		pods := kube.CoreV1().Pods(namespace)
		pod, err := pods.Get(ctx, "populate-target", meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Spec.Volumes).To(HaveLen(2))
		name := pod.Spec.Volumes[1].Secret.SecretName
		Expect(name).To(HavePrefix("offload-session-"))
		Expect(pod.Spec.Containers[0].VolumeMounts[0].ReadOnly).To(BeTrue())
		Expect(pod.Spec.Containers[0].Env).To(ContainElement(core.EnvVar{Name: "STORAGE_HOSTNAME", Value: "array.example"}))
		pod.Status = core.PodStatus{Phase: core.PodRunning, PodIP: "192.0.2.42"}
		_, err = pods.UpdateStatus(ctx, pod, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Reconcile(ctx, cm.Name)).To(Succeed())
		secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(secret.Data["session.json"]).To(MatchJSON("{\"generation\":2,\"token\":\"fixture\"}"))
		Expect(kube.CoreV1().Secrets("admin").Delete(ctx, array.Name, meta.DeleteOptions{})).To(Succeed())
		Expect(c.Sources.Delete(ctx, array)).To(Succeed())
		Expect(c.Reconcile(ctx, cm.Name)).To(HaveOccurred())
		live, err := pods.List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Items).To(BeEmpty())
	})
	It("sweeps unused sessions after restart with no work left", func() {
		install()
		kube = fake.NewSimpleClientset(&core.Secret{
			ObjectMeta: meta.ObjectMeta{Name: "offload-session-old", Namespace: namespace, UID: "unused", ResourceVersion: "1"},
			Type:       "forklift.konveyor.io/flashsystem",
		})
		c.Client = kube
		c.Sessions = session.New(kube, namespace)
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- c.Run(runCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done, "5s").Should(Receive(BeNil()))
		})
		Eventually(func() int {
			secrets, err := kube.CoreV1().Secrets(namespace).List(ctx, meta.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			return len(secrets.Items)
		}, "2s").Should(BeZero())
	})
})
