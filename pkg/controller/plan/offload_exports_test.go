package plan

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	admission "k8s.io/api/admissionregistration/v1"
	auth "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	cdi "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	planapi "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/plan"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	planbase "github.com/kubev2v/forklift/pkg/controller/plan/adapter/base"
	"github.com/kubev2v/forklift/pkg/controller/plan/adapter/vsphere"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/testutil"
	inventory "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	webbase "github.com/kubev2v/forklift/pkg/controller/provider/web/base"
	model "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
)

type offloadInventory struct {
	webbase.Client
	vm   model.VM
	host model.Host
}

func (i *offloadInventory) VM(_ *ref.Ref) (any, error) {
	return &i.vm, nil
}

func (i *offloadInventory) Find(obj any, _ ref.Ref) error {
	switch dst := obj.(type) {
	case *model.VM:
		*dst = i.vm
	case *model.Host:
		*dst = i.host
	case *model.Datastore:
		dst.ID = "ds-1"
	default:
		return webbase.NotFoundError{}
	}
	return nil
}

func (i *offloadInventory) List(_ any, _ ...webbase.Param) error {
	return nil
}

func (i *offloadInventory) Get(obj any, id string) error {
	return i.Find(obj, ref.Ref{ID: id})
}

var _ = Describe("vSphere offload credential exports", func() {
	var (
		k               *KubeVirt
		vm              *planapi.VMStatus
		writes          []*core.Secret
		allowed         map[client.ObjectKey]bool
		stopAfterPVC    error
		deniedNamespace string
	)

	BeforeEach(func() {
		GinkgoT().Setenv("POD_NAMESPACE", "installation")
		stopAfterPVC = nil
		deniedNamespace = ""
		k = createKubeVirt()
		Expect(auth.AddToScheme(k.Scheme())).To(Succeed())
		Expect(storage.AddToScheme(k.Scheme())).To(Succeed())
		Expect(cdi.AddToScheme(k.Scheme())).To(Succeed())
		original := *Settings
		Settings.CopyOffload = true
		Settings.VirtV2vContainerRequestsCpu = "100m"
		Settings.VirtV2vContainerRequestsMemory = "128Mi"
		Settings.VirtV2vContainerLimitsCpu = "1"
		Settings.VirtV2vContainerLimitsMemory = "512Mi"
		DeferCleanup(func() { *Settings = original })
		Expect(admission.AddToScheme(k.Scheme())).To(Succeed())
		vm = &planapi.VMStatus{}
		vm.Ref = ref.Ref{ID: "vm-17", Name: "guest"}
		vm.Warm = &planapi.Warm{}
		k.Plan.Status.Migration.VMs = []*planapi.VMStatus{vm}
		inv := &offloadInventory{}
		inv.host.ID, inv.host.ManagementServerIp, inv.host.Path, inv.host.Thumbprint = "host-1", "192.0.2.1", "/dc/host/esx", "esxi-thumbprint"
		inv.vm.ID, inv.vm.Name, inv.vm.Host, inv.vm.UUID = vm.ID, vm.Name, inv.host.ID, "guest-uuid"
		inv.vm.ConnectionState, inv.vm.ChangeTrackingEnabled, inv.vm.CpuCount, inv.vm.CoresPerSocket = "connected", true, 2, 1
		inv.vm.Disks = []inventory.Disk{{Datastore: inventory.Ref{ID: "ds-1"}, File: "[ds] guest/disk.vmdk", ParentFile: "[ds] guest/parent.vmdk", Bus: inventory.SCSI, Key: 2000, Capacity: 1 << 20}}
		k.Source.Inventory = inv
		k.Plan.ObjectMeta = meta.ObjectMeta{Name: "test-plan", Namespace: "plans", UID: "plan-uid", Generation: 1}
		k.Plan.Spec.TargetNamespace = "target"
		k.Plan.Spec.Provider.Source = core.ObjectReference{Name: "vc", Namespace: "providers"}
		k.Plan.Spec.Provider.Destination = core.ObjectReference{Name: "host", Namespace: "providers"}
		k.Plan.Spec.Map.Storage = core.ObjectReference{Name: "storage", Namespace: "plans"}
		k.Plan.Spec.Map.Network = core.ObjectReference{Name: "network", Namespace: "plans"}
		k.Migration.ObjectMeta = meta.ObjectMeta{Name: "migration", Namespace: "plans", UID: "migration-uid", Generation: 1}
		k.Migration.Spec.Plan = core.ObjectReference{Name: k.Plan.Name, Namespace: k.Plan.Namespace}
		k.Plan.Spec.Type = api.MigrationWarm

		k.Map.Network = &api.NetworkMap{
			ObjectMeta: meta.ObjectMeta{Name: "network", Namespace: "plans", UID: "network-uid", Generation: 1},
			Spec:       api.NetworkMapSpec{Provider: k.Plan.Spec.Provider},
		}
		k.Plan.Map.Network = k.Map.Network
		k.Map.Storage = &api.StorageMap{ObjectMeta: meta.ObjectMeta{Name: "storage", Namespace: "plans", UID: "storage-uid", Generation: 1}, Spec: api.StorageMapSpec{Provider: k.Plan.Spec.Provider, Map: []api.StoragePair{{
			Source: ref.Ref{ID: "ds-1"}, Destination: api.DestinationStorage{StorageClass: "fast"},
			OffloadPlugin: &api.OffloadPlugin{VSphereXcopyPluginConfig: &api.VSphereXcopyPluginConfig{SecretRef: "array", StorageVendorProduct: "pureFlashArray"}},
		}}}}
		k.Plan.Map.Storage = k.Map.Storage
		k.Source.Provider = &api.Provider{
			ObjectMeta: meta.ObjectMeta{Name: "vc", Namespace: "providers", UID: "vc-uid", Generation: 1},
			Spec:       api.ProviderSpec{Type: ptr.To(api.VSphere), URL: "https://vc.example/sdk", Secret: core.ObjectReference{Name: "login", Namespace: "providers"}},
		}
		k.Source.Provider.Status.Fingerprint = "vc-thumbprint"
		k.Plan.Provider.Source = k.Source.Provider
		k.Destination.Provider = &api.Provider{ObjectMeta: meta.ObjectMeta{Name: "host", Namespace: "providers", UID: "host-uid", Generation: 1}, Spec: api.ProviderSpec{Type: ptr.To(api.OpenShift)}}
		k.Plan.Provider.Destination = k.Destination.Provider
		k.Source.Secret = &core.Secret{
			ObjectMeta: meta.ObjectMeta{Name: "login", Namespace: "providers"},
			Data: map[string][]byte{
				"user": []byte("vc-user"), "password": []byte("vc-password"), "cacert": []byte("vc-ca"),
				"private-key": []byte("ssh-key"), "token": []byte("flash-token"), "other": []byte("extra-value"),
			},
		}
		allowed = map[client.ObjectKey]bool{client.ObjectKeyFromObject(k.Source.Secret): true}
		writes = nil
		record := func(o client.Object) {
			if s, ok := o.(*core.Secret); ok {
				writes = append(writes, s.DeepCopy())
			}
		}
		array := &core.Secret{ObjectMeta: meta.ObjectMeta{Name: "array", Namespace: "providers"}, Data: map[string][]byte{"password": []byte("array-password")}}
		decoy := &core.Secret{ObjectMeta: meta.ObjectMeta{Name: "unlock", Namespace: "plans"}, Data: map[string][]byte{"passphrase": []byte("wrong-key")}}
		unlock := &core.Secret{ObjectMeta: meta.ObjectMeta{Name: "unlock", Namespace: "keys"}, Data: map[string][]byte{"passphrase": []byte("unlock-key")}}
		sc := &storage.StorageClass{ObjectMeta: meta.ObjectMeta{Name: "fast"}}
		network := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "config.openshift.io/v1", "kind": "Network",
			"metadata": map[string]any{"name": "cluster"},
			"status":   map[string]any{"clusterNetwork": []any{map[string]any{"cidr": "10.128.0.0/14"}}},
		}}
		objects := append(testutil.Install("installation"), network, sc, decoy, unlock, array, k.Source.Secret, k.Source.Provider, k.Destination.Provider, k.Map.Network)
		k.Client = fake.NewClientBuilder().WithScheme(k.Scheme()).WithObjects(objects...).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if sar, ok := obj.(*auth.SubjectAccessReview); ok {
						a := sar.Spec.ResourceAttributes
						sar.Status.Allowed = sar.Spec.User == "admin" || a.Resource != "secrets" || a.Verb != "get" || allowed[client.ObjectKey{Namespace: a.Namespace, Name: a.Name}]
						if a.Verb == "create" && a.Resource == "secrets" && a.Namespace == deniedNamespace {
							sar.Status.Allowed = false
						}
						return nil
					}
					record(obj)
					if err := c.Create(ctx, obj, opts...); err != nil {
						return err
					}
					if _, ok := obj.(*core.PersistentVolumeClaim); ok {
						return stopAfterPVC
					}
					return nil
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					record(obj)
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
		k.Destination.Client = k.Client
	})

	JustBeforeEach(func() {
		k.Plan.Spec.VMs = []planapi.VM{vm.VM}
		Expect(testutil.Approve(k.Client, k.Map.Storage, "admin")).To(Succeed())
		Expect(testutil.Approve(k.Client, k.Plan, "migrator")).To(Succeed())
		Expect(testutil.Approve(k.Client, k.Migration, "migrator")).To(Succeed())
		var err error
		v := &vsphere.Adapter{}
		k.Builder, err = v.Builder(k.Context)
		Expect(err).NotTo(HaveOccurred())
		k.Ensurer, err = v.Ensurer(k.Context)
		Expect(err).NotTo(HaveOccurred())
	})

	It("rejects unauthorized preflight inspection before copying credentials into the Plan namespace", func() {
		delete(allowed, client.ObjectKeyFromObject(k.Source.Secret))
		_, err := k.CreateDeepInspectionConversion(vm, "snapshot-1", k.Plan.Name, string(k.Plan.UID))
		Expect(err).To(HaveOccurred())
		Expect(writes).To(BeEmpty())
	})

	It("writes only the Provider connection for the Plan inspection pod, including retries", func() {
		for range 2 {
			cr, err := k.CreateDeepInspectionConversion(vm, "snapshot-1", k.Plan.Name, string(k.Plan.UID))
			Expect(err).NotTo(HaveOccurred())
			Expect(cr.Spec.Connection.Secret.Namespace).To(Equal("plans"))
			Expect(cr.Spec.TargetNamespace).To(Equal("plans"))
		}
		Expect(writes).To(HaveLen(2))
		for _, s := range writes {
			Expect(s.Namespace).To(Equal("plans"))
			Expect(s.Data).To(Equal(map[string][]byte{
				"url": []byte("https://vc.example/sdk"), "fingerprint": []byte("vc-thumbprint"),
				"user": []byte("vc-user"), "password": []byte("vc-password"),
			}))
		}
	})

	Context("with a separate disk-unlock Secret", func() {
		BeforeEach(func() {
			vm.LUKS = core.ObjectReference{Name: "unlock", Namespace: "keys"}
		})
		DescribeTable("creates just one login and the requested disk-unlock Secret for in-place conversion",
			func(useCR bool) {
				Expect(k.Create(context.TODO(), &core.PersistentVolumeClaim{ObjectMeta: meta.ObjectMeta{
					Name: "guest-disk", Namespace: "target", Labels: map[string]string{"vmID": vm.ID, "migration": string(k.Migration.UID)},
					Annotations: map[string]string{"forklift.konveyor.io/disk-source": "[ds] guest/disk.vmdk", "copy-offload": "[ds] guest/disk.vmdk"},
				}})).To(Succeed())
				allowed[client.ObjectKey{Name: "unlock", Namespace: "keys"}] = true
				var ready bool
				var err error
				if useCR {
					ready, err = k.EnsureConversion(vm, api.InPlace, k.Plan.Name, k.Plan.Namespace, string(k.Plan.UID), k.Migration, nil)
				} else {
					ready, err = k.EnsureGuestConversionPod(vm, nil)
				}
				Expect(err).NotTo(HaveOccurred())
				if useCR {
					cr, lookupErr := k.GetGuestConversion(vm)
					Expect(lookupErr).NotTo(HaveOccurred())
					Expect(cr).NotTo(BeNil())
					Expect(cr.Spec.DiskEncryption.Secret.Namespace).To(Equal("target"))
				} else {
					Expect(ready).To(BeTrue())
				}
				Expect(writes).To(HaveLen(2))
				for _, s := range writes {
					Expect(s.Namespace).To(Equal("target"))
				}
				Expect([]map[string][]byte{writes[0].Data, writes[1].Data}).To(ConsistOf(
					map[string][]byte{"accessKeyId": []byte("vc-user"), "secretKey": []byte("vc-password"), "cacert": []byte("vc-ca")},
					map[string][]byte{"passphrase": []byte("unlock-key")},
				))
			},
			Entry("direct pod", false),
			Entry("Conversion CR", true),
		)
		It("does not stage the unlock key if login delivery is denied", func() {
			allowed[client.ObjectKey{Name: "unlock", Namespace: "keys"}] = true
			delete(allowed, client.ObjectKeyFromObject(k.Source.Secret))
			_, err := k.EnsureGuestInspectionPod(vm, &planapi.Step{})
			Expect(err).To(HaveOccurred())
			Expect(writes).To(BeEmpty())
		})
		It("checks disk-unlock permission before writing target credentials", func() {
			_, err := k.EnsureGuestInspectionPod(vm, &planapi.Step{})
			Expect(err).To(HaveOccurred())
			Expect(writes).To(BeEmpty())
		})
		It("checks its permission before writing either copy for inspection", func() {
			_, err := k.CreateDeepInspectionConversion(vm, "snapshot-1", k.Plan.Name, string(k.Plan.UID))
			Expect(err).To(HaveOccurred())
			Expect(writes).To(BeEmpty())
		})

	})

	It("denies CDI credential delivery even if migration through a shared map is allowed", func() {
		delete(allowed, client.ObjectKeyFromObject(k.Source.Secret))
		_, err := k.DataVolumes(vm)
		Expect(err).To(HaveOccurred())
		Expect(writes).To(BeEmpty())
	})

	Context("with a Host transfer network", func() {
		var login *core.Secret
		BeforeEach(func() {
			host := &api.Host{ObjectMeta: meta.ObjectMeta{Name: "esxi", Namespace: "providers", UID: "esxi-uid", Generation: 1}}
			host.Spec.Provider = k.Plan.Spec.Provider.Source
			host.Spec.Ref = ref.Ref{ID: "host-1"}
			host.Spec.IpAddress = "192.0.2.1"
			host.Spec.Secret = core.ObjectReference{Name: "host-login", Namespace: "providers"}
			host.Status.ObservedGeneration = 1
			host.Status.SetCondition(libcnd.Condition{Type: libcnd.Ready, Status: libcnd.True, Category: libcnd.Required})
			login = &core.Secret{ObjectMeta: meta.ObjectMeta{Name: "host-login", Namespace: "providers"}, Data: map[string][]byte{
				"user": []byte("esxi-user"), "password": []byte("esxi-password"), "ca.crt": []byte("esxi-ca"), "other": []byte("private-data"),
			}}
			Expect(k.Create(context.TODO(), host)).To(Succeed())
			Expect(k.Create(context.TODO(), login)).To(Succeed())
			writes = nil
		})

		Context("with a disk-unlock alias for the Host credential", func() {
			BeforeEach(func() {
				vm.LUKS = core.ObjectReference{Name: login.Name, Namespace: login.Namespace}
				allowed[client.ObjectKeyFromObject(login)] = true
			})
			It("rejects the alias even when the login itself is authorized", func() {
				_, err := k.EnsureGuestInspectionPod(vm, &planapi.Step{})
				Expect(err).To(HaveOccurred())
				Expect(writes).To(BeEmpty())
			})
		})
		It("pairs the permitted Provider login with its libvirt URL in direct inspection", func() {
			ready, err := k.EnsureGuestInspectionPod(vm, &planapi.Step{})
			Expect(err).NotTo(HaveOccurred())
			Expect(ready).To(BeTrue())
			pods := &core.PodList{}
			Expect(k.List(context.TODO(), pods, client.InNamespace("target"))).To(Succeed())
			Expect(pods.Items).To(HaveLen(1))
			Expect(pods.Items[0].Spec.Containers[0].Env).To(ContainElement(core.EnvVar{
				Name: "V2V_libvirtURL", Value: "vpx://vc-user@vc.example/dc/host/esx?cacert=/opt/ca-bundle.crt",
			}))
			Expect(writes).To(HaveLen(1))
			Expect(writes[0].Data).To(Equal(map[string][]byte{
				"accessKeyId": []byte("vc-user"), "secretKey": []byte("vc-password"), "cacert": []byte("vc-ca"),
			}))
		})

		It("uses the Provider endpoint when the Host login cannot be exported", func() {
			dvs, err := k.DataVolumes(vm)
			Expect(err).NotTo(HaveOccurred())
			Expect(dvs).To(HaveLen(1))
			Expect(dvs[0].Spec.Source.VDDK.URL).To(Equal("https://vc.example/sdk"))
			Expect(dvs[0].Spec.Source.VDDK.Thumbprint).To(Equal("vc-thumbprint"))
			Expect(writes).To(HaveLen(1))
			Expect(writes[0].Data).To(Equal(map[string][]byte{
				"accessKeyId": []byte("vc-user"), "secretKey": []byte("vc-password"),
			}))
		})

		Context("when preparing a warm PVC", func() {
			BeforeEach(func() {
				// Keep the optional datastore lookup local.
				Expect(k.Get(context.TODO(), client.ObjectKeyFromObject(k.Source.Provider), k.Source.Provider)).To(Succeed())
				k.Source.Provider.Spec.URL = "https://127.0.0.1:0/sdk"
				Expect(k.Update(context.TODO(), k.Source.Provider)).To(Succeed())
				stopAfterPVC = errors.New("interrupted after PVC creation")
			})

			It("prepares one host-aware CDI import Secret before the PVC and reuses it on adoption", func() {
				allowed[client.ObjectKeyFromObject(login)] = true
				_, err := k.PopulatorVolumes(vm.Ref)
				Expect(err).To(MatchError(ContainSubstring(stopAfterPVC.Error())))
				pvcs := &core.PersistentVolumeClaimList{}
				Expect(k.List(context.TODO(), pvcs, client.InNamespace("target"))).To(Succeed())
				Expect(pvcs.Items).To(HaveLen(1))
				pvc := pvcs.Items[0]
				Expect(pvc.Annotations[planbase.AnnEndpoint]).To(Equal("https://192.0.2.1/sdk"))
				Expect(pvc.Annotations[planbase.AnnThumbprint]).To(Equal("esxi-thumbprint"))
				key := client.ObjectKey{Namespace: "target", Name: pvc.Annotations[planbase.AnnSecret]}
				secret := &core.Secret{}
				Expect(k.Get(context.TODO(), key, secret)).To(Succeed())
				expected := map[string][]byte{"accessKeyId": []byte("esxi-user"), "secretKey": []byte("esxi-password")}
				Expect(secret.Data).To(Equal(expected))
				for range 2 {
					dvs, dvErr := k.DataVolumes(vm)
					Expect(dvErr).NotTo(HaveOccurred())
					Expect(dvs).To(HaveLen(1))
					Expect(dvs[0].Spec.Source.VDDK.SecretRef).To(Equal(key.Name))
					Expect(dvs[0].Name).To(Equal(pvc.Name))
					Expect(dvs[0].Annotations[planbase.AnnAllowClaimAdoption]).To(Equal("true"))
				}
				for _, s := range writes {
					if s.Labels[kDV] == "true" {
						Expect(s.Data).To(Equal(expected))
					}
				}
			})
		})
		Context("when using a Provider login instead of a restricted Host", func() {
			var guest *object.VirtualMachine
			BeforeEach(func() {
				ctx := context.TODO()
				sim := simulator.VPX()
				Expect(sim.Create()).To(Succeed())
				DeferCleanup(sim.Remove)
				server := sim.Service.NewServer()
				DeferCleanup(server.Close)
				vc, err := govmomi.NewClient(ctx, server.URL, true)
				Expect(err).NotTo(HaveOccurred())
				guest, err = find.NewFinder(vc.Client, false).VirtualMachine(ctx, "/DC0/vm/DC0_H0_VM0")
				Expect(err).NotTo(HaveOccurred())
				inv := k.Source.Inventory.(*offloadInventory)
				inv.vm.UUID = guest.UUID(ctx)
				inv.host.ManagementServerIp = "127.0.0.1"
				host := &api.Host{}
				Expect(k.Get(ctx, client.ObjectKey{Namespace: "providers", Name: "esxi"}, host)).To(Succeed())
				host.Spec.IpAddress = inv.host.ManagementServerIp
				Expect(k.Update(ctx, host)).To(Succeed())
				Expect(k.Get(ctx, client.ObjectKeyFromObject(k.Source.Provider), k.Source.Provider)).To(Succeed())
				url := *server.URL
				url.User = nil
				k.Source.Provider.Spec.URL = url.String()
				Expect(k.Update(ctx, k.Source.Provider)).To(Succeed())
				k.Source.Secret.Data["insecureSkipVerify"] = []byte("true")
				stopAfterPVC = errors.New("interrupted after PVC creation")
			})

			It("resolves the base and next incremental checkpoint on the Provider", func() {
				ctx := context.TODO()
				snapshot := func(name string) string {
					task, err := guest.CreateSnapshot(ctx, name, "", false, true)
					Expect(err).NotTo(HaveOccurred())
					Expect(task.Wait(ctx)).To(Succeed())
					snap, err := guest.FindSnapshot(ctx, name)
					Expect(err).NotTo(HaveOccurred())
					return snap.Value
				}
				base := snapshot("base")
				vm.Warm.Precopies = []planapi.Precopy{{Snapshot: base, Deltas: []planapi.DiskDelta{{Disk: "[ds] guest/disk.vmdk", DeltaID: "delta-1"}}}}
				_, err := k.PopulatorVolumes(vm.Ref)
				Expect(err).To(MatchError(ContainSubstring(stopAfterPVC.Error())))
				pvcs := &core.PersistentVolumeClaimList{}
				Expect(k.List(ctx, pvcs, client.InNamespace("target"))).To(Succeed())
				Expect(pvcs.Items).To(HaveLen(1))
				Expect(pvcs.Items[0].Annotations[planbase.AnnCurrentCheckpoint]).To(Equal(base))
				dvs, err := k.DataVolumes(vm)
				Expect(err).NotTo(HaveOccurred())
				Expect(dvs).To(HaveLen(1))
				provider, err := (&vsphere.Adapter{}).Client(k.Context)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(provider.Close)
				Expect(provider.SetCheckpoints(vm.Ref, vm.Warm.Precopies, dvs, false, k.loadHosts)).To(Succeed())
				next := snapshot("next")
				vm.Warm.Precopies = append(vm.Warm.Precopies, planapi.Precopy{Snapshot: next})
				Expect(provider.SetCheckpoints(vm.Ref, vm.Warm.Precopies, dvs, false, k.loadHosts)).To(Succeed())
				Expect(dvs[0].Spec.Checkpoints).To(Equal([]cdi.DataVolumeCheckpoint{{Current: base}, {Current: next, Previous: "delta-1"}}))
			})
		})

		It("uses only the authorized Host login and its endpoint for CDI", func() {
			delete(allowed, client.ObjectKeyFromObject(k.Source.Secret))
			allowed[client.ObjectKeyFromObject(login)] = true
			dvs, err := k.DataVolumes(vm)
			Expect(err).NotTo(HaveOccurred())
			Expect(dvs).To(HaveLen(1))
			Expect(dvs[0].Spec.Source.VDDK.URL).To(Equal("https://192.0.2.1/sdk"))
			Expect(dvs[0].Spec.Source.VDDK.Thumbprint).To(Equal("esxi-thumbprint"))
			Expect(writes).To(HaveLen(1))
			Expect(writes[0].Data).To(Equal(map[string][]byte{
				"accessKeyId": []byte("esxi-user"), "secretKey": []byte("esxi-password"),
			}))
		})
	})

	Context("when a disk-unlock reference names the Provider login", func() {
		BeforeEach(func() {
			vm.LUKS = k.Source.Provider.Spec.Secret
		})
		It("prevents copying all Provider keys as passphrases", func() {
			_, err := k.CreateDeepInspectionConversion(vm, "snapshot-1", k.Plan.Name, string(k.Plan.UID))
			Expect(err).To(HaveOccurred())
			Expect(writes).To(BeEmpty())
		})
	})

	It("rechecks delivery in the Plan namespace on every inspection retry", func() {
		_, err := k.CreateDeepInspectionConversion(vm, "snapshot-1", k.Plan.Name, string(k.Plan.UID))
		Expect(err).NotTo(HaveOccurred())
		deniedNamespace = "plans"
		_, err = k.CreateDeepInspectionConversion(vm, "snapshot-1", k.Plan.Name, string(k.Plan.UID))
		Expect(err).To(HaveOccurred())
		Expect(writes).To(HaveLen(1))
	})

	It("checks delivery to the target namespace before starting warm disk creation", func() {
		deniedNamespace = "target"
		_, err := k.PopulatorVolumes(vm.Ref)
		Expect(err).To(HaveOccurred())
		Expect(writes).To(BeEmpty())
	})

})
