package populator_machinery_test

import (
	"context"
	"io"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	runtimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/session"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/testutil"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	machinery "github.com/kubev2v/forklift/pkg/lib-volume-populator/populator-machinery"
)

type workerTransport func(*http.Request) (*http.Response, error)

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
			Plan: work.Reference{UID: "plan"}, Migration: work.Reference{UID: "migration"}, StorageMap: work.Reference{UID: "map"},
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
			a.(k8stesting.CreateAction).GetObject().(*core.PersistentVolumeClaim).UID = "prime"
			return false, nil, nil
		})
		kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			a.(k8stesting.CreateAction).GetObject().(*core.Pod).UID = "worker"
			return false, nil, nil
		})
		c = machinery.VSphereController{
			Client:    kube,
			Sources:   runtimefake.NewClientBuilder().WithScheme(scheme).WithObjects(append(testutil.Install(namespace), source)...).Build(),
			Namespace: namespace, Image: "approved-image", LeaseNamespace: "custom-locks", LeaseDuration: "20", MaxInFlight: 1,
		}
	}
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
			ObjectMeta: meta.ObjectMeta{Name: "disk-pv", UID: "volume"},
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
		Expect(worker.Image).To(Equal("approved-image"))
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
