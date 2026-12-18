package plan_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/plan"
	"github.com/kubev2v/forklift/pkg/controller/base"
	plancontroller "github.com/kubev2v/forklift/pkg/controller/plan"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
)

var _ = Describe("Protected offload transfers", func() {
	var ctx context.Context
	var c client.Client
	var disk, other *core.ConfigMap
	var scope work.Scope
	BeforeEach(func() {
		ctx = context.TODO()
		scope = work.Scope{Namespace: "installation", Plan: "plan", Migration: "migration", VM: "vm"}
		record := work.Record{
			Version: work.Version, Target: types.NamespacedName{Namespace: "tenant", Name: "disk"}, TargetUID: "pvc", DataSourceUID: "source",
			Plan: work.Reference{UID: "plan"}, Migration: work.Reference{UID: "migration"}, StorageMap: work.Reference{UID: "map"},
			Source: work.Reference{Namespace: "management", UID: "provider"}, Destination: work.Reference{UID: "destination"},
			ProviderSecret: types.NamespacedName{Namespace: "management", Name: "provider"}, ArraySecret: types.NamespacedName{Namespace: "management", Name: "array"},
			Spec: api.VSphereXcopyVolumePopulatorSpec{VmId: "vm", VmdkPath: "[ds] disk.vmdk"}, Driver: "driver", StorageClassUID: "class", Capacity: 1 << 30,
		}
		var err error
		disk, err = record.Build(scope.Namespace)
		Expect(err).NotTo(HaveOccurred())
		disk.UID = "job"
		record.Plan.UID = "different"
		record.TargetUID = "unrelated"
		other, err = record.Build(scope.Namespace)
		Expect(err).NotTo(HaveOccurred())
		other.UID = "other"
		other.Labels = map[string]string{"plan": "plan", "migration": "migration", "vmID": "vm"}
		c = fake.NewClientBuilder().WithObjects(disk, other).Build()
	})
	It("requests cancellation by work identity and waits for cleanup acknowledgement", func() {
		done, err := scope.Cancel(ctx, c)
		Expect(err).NotTo(HaveOccurred())
		Expect(done).To(BeFalse())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), disk)).To(Succeed())
		Expect(disk.Annotations).To(HaveKeyWithValue(work.AnnCancel, "true"))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(other), other)).To(Succeed())
		Expect(other.Annotations).To(BeEmpty())
		disk.Annotations[work.AnnCleaned] = "true"
		Expect(c.Update(ctx, disk)).To(Succeed())
		done, err = scope.Cancel(ctx, c)
		Expect(err).NotTo(HaveOccurred())
		Expect(done).To(BeTrue())
	})
	DescribeTable("reflects only protected progress for the registered task", func(result string, cleaned, complete, failed bool) {
		claim := &core.PersistentVolumeClaim{ObjectMeta: meta.ObjectMeta{Name: "disk", Namespace: "tenant", UID: "pvc", Annotations: map[string]string{"copy-offload": "different"}}}
		claim.Status.Phase = core.ClaimBound
		claim.Spec.VolumeName = "volume"
		key := client.ObjectKeyFromObject(disk)
		Expect(c.Get(ctx, key, disk)).To(Succeed())
		disk.Annotations = map[string]string{work.AnnResult: result, work.AnnMetrics: `{"progress":"42","result":"success"}`, "forklift.konveyor.io/offload-pv-name": "volume"}
		if cleaned {
			disk.Annotations[work.AnnCleaned] = "true"
		}
		Expect(c.Update(ctx, disk)).To(Succeed())
		task := &plan.Task{Name: "[ds] disk.vmdk"}
		task.Progress.Total = 100
		step := &plan.Step{Tasks: []*plan.Task{task}}
		seen, err := scope.Reflect(ctx, c, step, []*core.PersistentVolumeClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(seen).To(HaveKey(task.Name))
		Expect(task.MarkedCompleted()).To(Equal(complete))
		Expect(task.HasError()).To(Equal(failed))
		if complete {
			Expect(task.Progress.Completed).To(Equal(int64(100)))
		} else {
			Expect(task.Progress.Completed).To(Equal(int64(42)))
		}
	}, Entry("pending despite tenant binding", "", false, false, false),
		Entry("failed copy", work.Failed, true, false, true),
		Entry("unknown worker outcome", work.Recovery, false, false, true),
		Entry("waiting for cleanup", work.Succeeded, false, false, false),
		Entry("confirmed handoff", work.Succeeded, true, true, false))
	It("requests archive cleanup and requeues before Provider validation", func() {
		GinkgoT().Setenv("POD_NAMESPACE", scope.Namespace)
		p := &api.Plan{ObjectMeta: meta.ObjectMeta{Namespace: "plans", Name: "plan", UID: scope.Plan, Annotations: map[string]string{"forklift.konveyor.io/offload-approval-v1": "fixture"}}}
		p.Spec.Archived = true
		scheme := runtime.NewScheme()
		Expect(core.AddToScheme(scheme)).To(Succeed())
		Expect(api.SchemeBuilder.AddToScheme(scheme)).To(Succeed())
		c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(p, disk, other).Build()
		r := plancontroller.Reconciler{Reconciler: base.Reconciler{Client: c, EventRecorder: events.NewFakeRecorder(5)}, APIReader: c}
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(p)})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(plancontroller.PollReQ))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(disk), disk)).To(Succeed())
		Expect(disk.Annotations).To(HaveKeyWithValue(work.AnnCancel, "true"))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(other), other)).To(Succeed())
		Expect(other.Annotations).To(BeEmpty())
	})
})
