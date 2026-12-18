package k8s_test

import (
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"certificate-tool/internal/k8s"
	"certificate-tool/internal/utils"
)

func fixture() (*core.PersistentVolumeClaim, *core.PersistentVolume, *storage.StorageClass) {
	claim := &core.PersistentVolumeClaim{
		ObjectMeta: meta.ObjectMeta{Name: "fixture", Namespace: "cert", UID: "fixture-uid"},
		Spec:       core.PersistentVolumeClaimSpec{VolumeName: "pv", StorageClassName: ptr.To("array"), VolumeMode: ptr.To(core.PersistentVolumeBlock)},
		Status:     core.PersistentVolumeClaimStatus{Phase: core.ClaimBound},
	}
	pv := &core.PersistentVolume{
		ObjectMeta: meta.ObjectMeta{Name: "pv", UID: "pv-uid"},
		Spec: core.PersistentVolumeSpec{
			StorageClassName: "array", VolumeMode: ptr.To(core.PersistentVolumeBlock),
			ClaimRef: &core.ObjectReference{Namespace: "cert", Name: "fixture", UID: "fixture-uid"},
			PersistentVolumeSource: core.PersistentVolumeSource{CSI: &core.CSIPersistentVolumeSource{
				Driver: "fixture.example", VolumeHandle: "id", VolumeAttributes: map[string]string{"Name": "lun1", "unrelated": "omit"},
			}},
		},
		Status: core.PersistentVolumeStatus{Phase: core.VolumeBound},
	}
	sc := &storage.StorageClass{ObjectMeta: meta.ObjectMeta{Name: "array"}, Provisioner: "fixture.example"}
	return claim, pv, sc
}

func TestFixtureVolume(t *testing.T) {
	ctx := context.Background()
	claim, pv, sc := fixture()
	client := fake.NewSimpleClientset(claim, pv, sc)
	err := k8s.EnsurePopulatorPod(ctx, client, "cert", "copy", "worker", "test", utils.VM{}, "powerflex", "fixture", "array")
	if err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods("cert").Get(ctx, "copy", meta.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	worker := pod.Spec.Containers[0]
	if pod.Spec.ServiceAccountName != "forklift-cert-worker" || !slices.ContainsFunc(worker.Env, func(env core.EnvVar) bool {
		return env.Name == "HOST_LEASE_NAMESPACE" && env.Value == "cert"
	}) {
		t.Fatal("worker must use its dedicated lease-only identity and namespace")
	}
	args := worker.Args
	index := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "--target-volume=") })
	if index < 0 {
		t.Fatal("missing destination")
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(args[index], "--target-volume="))
	if err != nil || string(data) != `{"name":"pv","volumeHandle":"id","volumeAttributes":{"Name":"lun1"}}` {
		t.Fatalf("unexpected fixture destination: %s, %v", data, err)
	}
}

func TestFixtureMismatch(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*core.PersistentVolume)
	}{
		{"other owner", func(pv *core.PersistentVolume) { pv.Spec.ClaimRef.UID = "replaced" }},
		{"missing handle", func(pv *core.PersistentVolume) { pv.Spec.CSI.VolumeHandle = "" }},
		{"wrong driver", func(pv *core.PersistentVolume) { pv.Spec.CSI.Driver = "other" }},
		{"wrong class", func(pv *core.PersistentVolume) { pv.Spec.StorageClassName = "other" }},
		{"missing attribute", func(pv *core.PersistentVolume) { delete(pv.Spec.CSI.VolumeAttributes, "Name") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			claim, pv, sc := fixture()
			test.change(pv)
			client := fake.NewSimpleClientset(claim, pv, sc)
			if err := k8s.EnsurePopulatorPod(ctx, client, "cert", "copy", "worker", "test", utils.VM{}, "powerflex", "fixture", "array"); err == nil {
				t.Fatal("invalid destination accepted")
			}
			pods, err := client.CoreV1().Pods("cert").List(ctx, meta.ListOptions{})
			if err != nil || len(pods.Items) != 0 {
				t.Fatal("expected no worker")
			}
		})
	}
}

func TestFixtureDelayedBinding(t *testing.T) {
	ctx := context.Background()
	claim, pv, sc := fixture()
	claim.Spec.VolumeMode = ptr.To(core.PersistentVolumeFilesystem)
	pv.Spec.VolumeMode = ptr.To(core.PersistentVolumeFilesystem)
	pv.Spec.CSI.VolumeAttributes["backend"] = "pure_fa_file"
	sc.VolumeBindingMode = ptr.To(storage.VolumeBindingWaitForFirstConsumer)
	pending := claim.DeepCopy()
	pending.Status.Phase = core.ClaimPending
	pending.Spec.VolumeName = ""
	client := fake.NewSimpleClientset(pending, pv, sc)
	// Simulate binding as soon as the scheduler sees a consumer.
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*core.Pod)
		if pod.Name == "copy" {
			return false, nil, nil
		}
		if !slices.Equal(pod.Spec.Containers[0].Args, []string{"--version"}) || len(pod.Spec.Containers[0].EnvFrom) > 0 || ptr.Deref(pod.Spec.AutomountServiceAccountToken, true) {
			t.Fatal("binder must be credential-free")
		}
		err := client.Tracker().Update(core.SchemeGroupVersion.WithResource("persistentvolumeclaims"), claim, "cert")
		return false, nil, err
	})
	if err := k8s.EnsurePopulatorPod(ctx, client, "cert", "copy", "worker", "test", utils.VM{}, "pureFlashArray", "fixture", "array"); err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods("cert").Get(ctx, "copy", meta.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	worker := pod.Spec.Containers[0]
	if len(worker.VolumeDevices) > 0 || len(worker.VolumeMounts) != 1 || ptr.Deref(pod.Spec.AutomountServiceAccountToken, true) {
		t.Fatal("filesystem copy requires a filesystem mount and no API token")
	}
	if !slices.Contains(worker.Args, "--target-volume="+base64.StdEncoding.EncodeToString([]byte(`{"name":"pv","volumeHandle":"id","volumeAttributes":{"backend":"pure_fa_file"}}`))) {
		t.Fatal("missing NFS destination")
	}
}

func TestFixtureWorkerRole(t *testing.T) {
	role := k8s.NewRole("worker", "cert")
	if len(role.Rules) != 1 || !slices.Equal(role.Rules[0].APIGroups, []string{"coordination.k8s.io"}) || !slices.Equal(role.Rules[0].Resources, []string{"leases"}) || !slices.Equal(role.Rules[0].Verbs, []string{"get", "create", "update"}) {
		t.Fatal("certification worker should only have namespaced host lease access")
	}
}

func TestFlashSystemStandalone(t *testing.T) {
	ctx := context.Background()
	claim, pv, sc := fixture()
	client := fake.NewSimpleClientset(claim, pv, sc)
	err := k8s.EnsurePopulatorPod(ctx, client, "cert", "copy", "worker", "test", utils.VM{}, "flashsystem", "fixture", "array")
	if err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods("cert").Get(ctx, "copy", meta.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pod.Spec.Containers[0].Args, "--standalone-flashsystem") {
		t.Fatal("certification launcher must explicitly select its standalone login")
	}
}
