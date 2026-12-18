package populator_machinery_test

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	machinery "github.com/kubev2v/forklift/pkg/lib-volume-populator/populator-machinery"
)

func TestVSphereVolume(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "vSphere destination volume")
}

var _ = Describe("vSphere destination volume", func() {
	var (
		ctx      context.Context
		prime    *core.PersistentVolumeClaim
		pv       *core.PersistentVolume
		resolver machinery.VSphereVolumeResolver
	)

	BeforeEach(func() {
		ctx = context.Background()
		prime = &core.PersistentVolumeClaim{
			ObjectMeta: meta.ObjectMeta{Namespace: "protected", Name: "prime-a", UID: "prime-uid"},
			Spec: core.PersistentVolumeClaimSpec{
				StorageClassName: ptr.To("fast"),
				VolumeName:       "pv-a",
				VolumeMode:       ptr.To(core.PersistentVolumeBlock),
			},
			Status: core.PersistentVolumeClaimStatus{Phase: core.ClaimBound},
		}
		pv = &core.PersistentVolume{
			ObjectMeta: meta.ObjectMeta{Name: "pv-a", UID: "pv-uid"},
			Spec: core.PersistentVolumeSpec{
				StorageClassName: "fast",
				VolumeMode:       ptr.To(core.PersistentVolumeBlock),
				ClaimRef:         &core.ObjectReference{Namespace: "protected", Name: "prime-a", UID: "prime-uid"},
				PersistentVolumeSource: core.PersistentVolumeSource{CSI: &core.CSIPersistentVolumeSource{
					Driver: "driver.example.org", VolumeHandle: "disk-$(TOKEN)",
					VolumeAttributes: map[string]string{"Name": "lun1", "unrelated": "omit", "backend": "pure_fa_file"},
				}},
			},
			Status: core.PersistentVolumeStatus{Phase: core.VolumeBound},
		}
		resolver = machinery.VSphereVolumeResolver{
			StorageClass: &storage.StorageClass{ObjectMeta: meta.ObjectMeta{Name: "fast"}, Provisioner: "driver.example.org"},
			Vendor:       api.StorageVendorProductPowerFlex,
			Image:        "worker",
		}
	})

	It("passes only the verified block destination and the vendor's attributes", func() {
		resolver.Client = fake.NewSimpleClientset(prime, pv)
		resolved, err := resolver.EnsureBound(ctx, prime, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).NotTo(BeNil())
		Expect(resolved.PV.UID).To(Equal(pv.UID))
		Expect(resolved.Argument).To(HavePrefix("--target-volume="))
		payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(resolved.Argument, "--target-volume="))
		Expect(err).NotTo(HaveOccurred())
		Expect(payload).To(MatchJSON(`{"name":"pv-a","volumeHandle":"disk-$(TOKEN)","volumeAttributes":{"Name":"lun1"}}`))
	})

	DescribeTable("refuses an inconsistent binding", func(change func()) {
		expected := prime.DeepCopy()
		change()
		resolver.Client = fake.NewSimpleClientset(prime, pv)
		resolved, err := resolver.EnsureBound(ctx, expected, nil)
		Expect(err).To(HaveOccurred())
		Expect(resolved).To(BeNil())
	},
		Entry("replaced prime", func() { prime.UID = "replacement"; pv.Spec.ClaimRef.UID = prime.UID }),
		Entry("deleting prime", func() { prime.DeletionTimestamp = ptr.To(meta.Now()) }),
		Entry("prime of another class", func() { prime.Spec.StorageClassName = ptr.To("other") }),
		Entry("bound prime without a volume", func() { prime.Spec.VolumeName = "" }),
		Entry("deleted volume", func() { pv.DeletionTimestamp = ptr.To(meta.Now()) }),
		Entry("released volume", func() { pv.Status.Phase = core.VolumeReleased }),
		Entry("missing volume UID", func() { pv.UID = "" }),
		Entry("missing claim reference", func() { pv.Spec.ClaimRef = nil }),
		Entry("wrong namespace", func() { pv.Spec.ClaimRef.Namespace = "public" }),
		Entry("wrong name", func() { pv.Spec.ClaimRef.Name = "other" }),
		Entry("wrong UID", func() { pv.Spec.ClaimRef.UID = "other" }),
		Entry("wrong class", func() { pv.Spec.StorageClassName = "other" }),
		Entry("wrong volume mode", func() { pv.Spec.VolumeMode = ptr.To(core.PersistentVolumeFilesystem) }),
		Entry("non-CSI volume", func() { pv.Spec.CSI = nil }),
		Entry("wrong driver", func() { pv.Spec.CSI.Driver = "other" }),
		Entry("empty handle", func() { pv.Spec.CSI.VolumeHandle = " " }),
		Entry("missing vendor name", func() { delete(pv.Spec.CSI.VolumeAttributes, "Name") }),
	)

	DescribeTable("sends only attributes read by the selected storage adapter", func(vendor api.StorageVendorProduct, mode core.PersistentVolumeMode, expected string) {
		resolver.Vendor = vendor
		prime.Spec.VolumeMode = &mode
		pv.Spec.VolumeMode = &mode
		pv.Spec.CSI.VolumeAttributes = map[string]string{
			"Name": "vol", "Protocol": "FC", "storage_protocol": "iscsi", "internalName": "vol-1",
			"backend": "pure_fa_file", "pure_nfs_endpoint": "nfs", "pure_nfs_server": "server",
			"unrelated": "omit",
		}
		resolver.Client = fake.NewSimpleClientset(prime, pv)
		resolved, err := resolver.EnsureBound(ctx, prime, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).NotTo(BeNil())
		payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(resolved.Argument, "--target-volume="))
		Expect(err).NotTo(HaveOccurred())
		Expect(payload).To(MatchJSON(expected))
	},
		Entry("Pure filesystem NFS", api.StorageVendorProductPureFlashArray, core.PersistentVolumeFilesystem, `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)","volumeAttributes":{"backend":"pure_fa_file","pure_nfs_endpoint":"nfs","pure_nfs_server":"server"}}`),
		Entry("Pure block", api.StorageVendorProductPureFlashArray, core.PersistentVolumeBlock, `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)"}`),
		Entry("FlashSystem", api.StorageVendorProductFlashSystem, core.PersistentVolumeBlock, `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)"}`),
		Entry("Ontap", api.StorageVendorProductOntap, core.PersistentVolumeBlock, `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)","volumeAttributes":{"internalName":"vol-1"}}`),
		Entry("PowerStore", api.StorageVendorProductPowerStore, core.PersistentVolumeBlock, `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)","volumeAttributes":{"Name":"vol","Protocol":"FC"}}`),
		Entry("InfiniBox", api.StorageVendorProductInfinibox, core.PersistentVolumeBlock, `{"name":"pv-a","volumeHandle":"disk-$(TOKEN)","volumeAttributes":{"Name":"vol","storage_protocol":"iscsi"}}`),
	)

	DescribeTable("waits for immediate binding without creating any pods", func(mode core.PersistentVolumeMode) {
		prime.Spec.VolumeMode = &mode
		prime.Status.Phase = core.ClaimPending
		prime.Spec.VolumeName = ""
		resolver.Client = fake.NewSimpleClientset(prime)
		resolved, err := resolver.EnsureBound(ctx, prime, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(BeNil())
		pods, err := resolver.Client.CoreV1().Pods(prime.Namespace).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pods.Items).To(BeEmpty())
	},
		Entry("block XCOPY", core.PersistentVolumeBlock),
		Entry("filesystem NFS", core.PersistentVolumeFilesystem),
	)

	Context("when binding waits for the scheduler", func() {
		const selected = "volume.kubernetes.io/selected-node"
		var target *core.PersistentVolumeClaim
		var node *core.Node

		BeforeEach(func() {
			target = &core.PersistentVolumeClaim{ObjectMeta: meta.ObjectMeta{Annotations: map[string]string{selected: "worker-a"}}}
			node = &core.Node{ObjectMeta: meta.ObjectMeta{Name: "worker-a", Labels: map[string]string{"zone": "east", "rack": "a"}}}
			resolver.StorageClass.VolumeBindingMode = ptr.To(storage.VolumeBindingWaitForFirstConsumer)
			resolver.StorageClass.AllowedTopologies = []core.TopologySelectorTerm{
				{MatchLabelExpressions: []core.TopologySelectorLabelRequirement{{Key: "zone", Values: []string{"south"}}}},
				{MatchLabelExpressions: []core.TopologySelectorLabelRequirement{
					{Key: "zone", Values: []string{"east", "west"}},
					{Key: "rack", Values: []string{"a"}},
				}},
			}
		})

		It("waits for the target initialization pod to trigger selection", func() {
			delete(target.Annotations, selected)
			resolver.Client = fake.NewSimpleClientset(node)
			selectedNode, ready, err := resolver.GetSelectedNode(ctx, target)
			Expect(err).NotTo(HaveOccurred())
			Expect(ready).To(BeFalse())
			Expect(selectedNode).To(BeNil())
		})

		It("validates all topology requirements for the selected node", func() {
			resolver.Client = fake.NewSimpleClientset(node)
			selectedNode, ready, err := resolver.GetSelectedNode(ctx, target)
			Expect(err).NotTo(HaveOccurred())
			Expect(ready).To(BeTrue())
			Expect(selectedNode.Name).To(Equal("worker-a"))
			delete(node.Labels, "rack")
			resolver.Client = fake.NewSimpleClientset(node)
			_, ready, err = resolver.GetSelectedNode(ctx, target)
			Expect(err).To(HaveOccurred())
			Expect(ready).To(BeFalse())
		})

		DescribeTable("binds a pending prime with a credential-free first consumer", func(mode core.PersistentVolumeMode) {
			resolver.Vendor = api.StorageVendorProductPureFlashArray
			prime.Annotations = map[string]string{selected: "worker-a"}
			prime.Spec.VolumeMode = &mode
			pv.Spec.VolumeMode = &mode
			pending := prime.DeepCopy()
			pending.Spec.VolumeName = ""
			pending.Status.Phase = core.ClaimPending
			resolver.Client = fake.NewSimpleClientset(pending, pv, node)
			for range 2 {
				resolved, err := resolver.EnsureBound(ctx, pending, node)
				Expect(err).NotTo(HaveOccurred())
				Expect(resolved).To(BeNil())
			}
			pods, err := resolver.Client.CoreV1().Pods(prime.Namespace).List(ctx, meta.ListOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(pods.Items).To(HaveLen(1))
			pod := pods.Items[0]
			Expect(meta.IsControlledBy(&pod, prime)).To(BeTrue())
			Expect(pod.Spec.ServiceAccountName).To(Equal("forklift-populator"))
			Expect(pod.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
			Expect(pod.Spec.Volumes).To(HaveLen(1))
			Expect(pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal("prime-a"))
			Expect(pod.Spec.NodeName).To(BeEmpty())
			Expect(pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values).To(Equal([]string{"worker-a"}))
			Expect(pod.Spec.Containers[0].Args).To(Equal([]string{"--version"}))
			Expect(pod.Spec.Containers[0].EnvFrom).To(BeEmpty())
			Expect(pod.Spec.Containers[0].Env).To(BeEmpty())
			_, err = resolver.Client.CoreV1().PersistentVolumeClaims(prime.Namespace).Update(ctx, prime, meta.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			resolved, err := resolver.EnsureBound(ctx, pending, node)
			Expect(err).NotTo(HaveOccurred())
			Expect(resolved).NotTo(BeNil())
		},
			Entry("block XCOPY", core.PersistentVolumeBlock),
			Entry("filesystem NFS", core.PersistentVolumeFilesystem),
		)

		It("refuses a bound volume that cannot be used on the selected node", func() {
			prime.Annotations = map[string]string{selected: "worker-a"}
			pv.Spec.NodeAffinity = &core.VolumeNodeAffinity{Required: &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
				{MatchExpressions: []core.NodeSelectorRequirement{{Key: "zone", Operator: core.NodeSelectorOpIn, Values: []string{"west"}}}},
			}}}
			resolver.Client = fake.NewSimpleClientset(prime, pv, node)
			resolved, err := resolver.EnsureBound(ctx, prime, node)
			Expect(err).To(HaveOccurred())
			Expect(resolved).To(BeNil())
		})
	})

	DescribeTable("withholds the worker input on ownership changes or absent handles", func(mode core.PersistentVolumeMode, delayed bool) {
		resolver.Vendor = api.StorageVendorProductPureFlashArray
		prime.Spec.VolumeMode = &mode
		pv.Spec.VolumeMode = &mode
		var node *core.Node
		if delayed {
			resolver.StorageClass.VolumeBindingMode = ptr.To(storage.VolumeBindingWaitForFirstConsumer)
			node = &core.Node{ObjectMeta: meta.ObjectMeta{Name: "worker-a"}}
			prime.Annotations = map[string]string{"volume.kubernetes.io/selected-node": node.Name}
		}
		pv.Spec.ClaimRef.UID = "replaced"
		resolver.Client = fake.NewSimpleClientset(prime, pv)
		volume, err := resolver.EnsureBound(ctx, prime, node)
		Expect(err).To(HaveOccurred())
		Expect(volume).To(BeNil())
		pv.Spec.ClaimRef.UID = prime.UID
		pv.Spec.CSI.VolumeHandle = ""
		resolver.Client = fake.NewSimpleClientset(prime, pv)
		volume, err = resolver.EnsureBound(ctx, prime, node)
		Expect(err).To(HaveOccurred())
		Expect(volume).To(BeNil())
	},
		Entry("immediate block XCOPY", core.PersistentVolumeBlock, false),
		Entry("delayed block XCOPY", core.PersistentVolumeBlock, true),
		Entry("immediate filesystem NFS", core.PersistentVolumeFilesystem, false),
		Entry("delayed filesystem NFS", core.PersistentVolumeFilesystem, true),
	)
})
