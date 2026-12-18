package session_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/session"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
)

func TestSessions(t *testing.T) { RegisterFailHandler(Fail); RunSpecs(t, "FlashSystem sessions") }

type transport func(*http.Request) (*http.Response, error)

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) { return t(req) }

const protected = "custom-install"

func credential(name, account, host string) *core.Secret {
	return &core.Secret{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "admin", UID: types.UID("credential-" + name), ResourceVersion: "1"},
		Data: map[string][]byte{"STORAGE_HOSTNAME": []byte(host), "STORAGE_USERNAME": []byte(account), "STORAGE_PASSWORD": []byte("synthetic-password")}}
}

func disk(id string, source *core.Secret) (cm *core.ConfigMap, secret *core.Secret) {
	r := work.Record{Version: work.Version, TargetUID: types.UID(id), DataSourceUID: "data", Target: types.NamespacedName{Namespace: "tenant", Name: "disk"},
		Plan: work.Reference{UID: types.UID("plan-" + id)}, Migration: work.Reference{UID: types.UID("migration-" + id)}, StorageMap: work.Reference{UID: "map"},
		Source: work.Reference{UID: types.UID("provider-" + id), Namespace: "admin"}, Destination: work.Reference{UID: "destination"},
		ProviderSecret: types.NamespacedName{Namespace: "admin", Name: "provider"}, ArraySecret: types.NamespacedName{Namespace: "admin", Name: source.Name},
		Driver: "csi", StorageClassUID: "class", Capacity: 100, Spec: api.VSphereXcopyVolumePopulatorSpec{StorageVendorProduct: "flashsystem", VmId: "vm", VmdkPath: "disk"}}
	cm, err := r.Build(protected)
	Expect(err).NotTo(HaveOccurred())
	cm.UID = types.UID("work-" + id)
	secret = &core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: protected, Name: work.SecretName(r.TargetUID), UID: types.UID("disk-" + id),
		OwnerReferences: []meta.OwnerReference{{Name: cm.Name, UID: cm.UID, Kind: "ConfigMap", APIVersion: "v1", Controller: ptr.To(true)}}},
		Data: map[string][]byte{"STORAGE_HOSTNAME": source.Data["STORAGE_HOSTNAME"]}}
	return
}

var _ = Describe("controller-managed sessions", func() {
	var (
		kube                          *fake.Clientset
		loginCount                    atomic.Int32
		manager                       *session.Manager
		source, firstDisk, secondDisk *core.Secret
		first, second                 *core.ConfigMap
		array                         transport
	)
	ctx := context.Background()
	BeforeEach(func() {
		source = credential("primary", "user", "array.example")
		first, firstDisk = disk("one", source)
		second, secondDisk = disk("two", source)
		kube = fake.NewSimpleClientset(source, first, firstDisk, second, secondDisk)
		loginCount.Store(0)
		array = func(req *http.Request) (*http.Response, error) {
			result := fmt.Sprintf(`{"token":"synthetic-%d"}`, loginCount.Add(1))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(result))}, nil
		}
		manager = session.New(kube, protected)
		manager.Transport = array
	})
	It("shares a login across Plans and Providers only for the same approved array credential", func() {
		name, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(manager.Ensure(ctx, second, secondDisk, nil, 0)).To(Equal(name))
		Expect(loginCount.Load()).To(Equal(int32(1)))
		published, err := kube.CoreV1().Secrets(protected).Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(published.Data).To(HaveLen(1))
		Expect(published.Data["session.json"]).To(MatchJSON(`{"generation":1,"token":"synthetic-1"}`))
		names := []string{name}
		for _, other := range []*core.Secret{
			credential("alternate", "other-user", "array.example"),
			credential("second-array", "user", "second.example"),
			credential("independent", "user", "array.example"),
		} {
			_, err = kube.CoreV1().Secrets("admin").Create(ctx, other, meta.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			cm, secret := disk(other.Name, other)
			result, err := manager.Ensure(ctx, cm, secret, nil, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(names).NotTo(ContainElement(result))
			names = append(names, result)
		}
		Expect(loginCount.Load()).To(Equal(int32(4)))
	})

	It("excludes a second reconciler during cold login and reuses the publication after restart", func() {
		other := session.New(kube, protected)
		other.Transport = array
		var busy error
		manager.Transport = transport(func(req *http.Request) (*http.Response, error) {
			_, busy = other.Ensure(ctx, second, secondDisk, nil, 0)
			return array(req)
		})
		name, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(busy).To(HaveOccurred())
		Expect(other.Ensure(ctx, second, secondDisk, nil, 0)).To(Equal(name))
		Expect(loginCount.Load()).To(Equal(int32(1)))
	})

	It("rejects a stale publication and recovers after the login lease expires", func() {
		manager.Transport = transport(func(req *http.Request) (*http.Response, error) {
			source.ResourceVersion = "2"
			source.Data["STORAGE_PASSWORD"] = []byte("rotated")
			_, err := kube.CoreV1().Secrets("admin").Update(ctx, source, meta.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
			return array(req)
		})
		_, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).To(HaveOccurred())
		sessions, err := kube.CoreV1().Secrets(protected).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		for _, s := range sessions.Items {
			if !strings.HasPrefix(s.Name, "offload-session-") {
				continue
			}
			Expect(s.Data).To(BeEmpty())
			s.Annotations["forklift.konveyor.io/login-until"] = "2000-01-01T00:00:00Z"
			_, err = kube.CoreV1().Secrets(protected).Update(ctx, &s, meta.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		other := session.New(kube, protected)
		other.Transport = array
		name, err := other.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		source.ResourceVersion = "3"
		source.Data["STORAGE_PASSWORD"] = []byte("rotated-again")
		_, err = kube.CoreV1().Secrets("admin").Update(ctx, source, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(other.Ensure(ctx, second, secondDisk, nil, 0)).To(Equal(name))
		published, err := kube.CoreV1().Secrets(protected).Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(published.Data["session.json"]).To(MatchJSON(`{"generation":2,"token":"synthetic-3"}`))
	})

	run := func(cm *core.ConfigMap, id, name string) *core.Pod {
		pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: protected, Name: "populate-" + id, UID: types.UID("pod-" + id), OwnerReferences: []meta.OwnerReference{{Name: cm.Name, UID: cm.UID, Kind: "ConfigMap", APIVersion: "v1", Controller: ptr.To(true)}}},
			Spec: core.PodSpec{Containers: []core.Container{{Name: "worker"}}, ServiceAccountName: "forklift-populator"}, Status: core.PodStatus{Phase: core.PodRunning}}
		manager.Mount(&pod.Spec, name)
		live, err := kube.CoreV1().Pods(protected).Create(ctx, pod, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		return live
	}
	It("refreshes once for two live workers rejecting the same token", func() {
		name, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(manager.Ensure(ctx, second, secondDisk, nil, 0)).To(Equal(name))
		one, two := run(first, "one", name), run(second, "two", name)
		third := credential("alternate", "another-user", "array.example")
		_, err = kube.CoreV1().Secrets("admin").Create(ctx, third, meta.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		cm, secret := disk("three", third)
		separate, err := manager.Ensure(ctx, cm, secret, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		run(cm, "three", separate)
		Expect(one.Spec.Volumes).To(HaveLen(1))
		Expect(one.Spec.Volumes[0].Secret.SecretName).To(Equal(name))
		Expect(one.Spec.Volumes[0].Secret.Items).To(ConsistOf(core.KeyToPath{Key: "session.json", Path: "session.json"}))
		mount := one.Spec.Containers[0].VolumeMounts[0]
		Expect(mount.ReadOnly).To(BeTrue())
		Expect(mount.SubPath).To(BeEmpty())
		other := session.New(kube, protected)
		other.Transport = array
		hints := manager.RejectedGeneration("vsphere_xcopy_flashsystem_rejected_generation 1\n")
		Expect(hints).To(Equal(int64(1)))
		probes := 0
		manager.Transport = transport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/auth") {
				return array(req)
			}
			probes++
			Expect(req.Header.Get("X-Auth-Token")).To(Equal("synthetic-1"))
			_, busy := other.Ensure(ctx, second, secondDisk, two, hints)
			Expect(busy).To(HaveOccurred())
			return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
		})
		Expect(manager.Ensure(ctx, first, firstDisk, one, hints)).To(Equal(name))
		Expect(other.Ensure(ctx, second, secondDisk, two, hints)).To(Equal(name))
		Expect(loginCount.Load()).To(Equal(int32(3)))
		Expect(probes).To(Equal(1))
		published, err := kube.CoreV1().Secrets(protected).Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(published.Data["session.json"]).To(MatchJSON(`{"generation":2,"token":"synthetic-3"}`))
		unchanged, err := kube.CoreV1().Secrets(protected).Get(ctx, separate, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(unchanged.Data["session.json"]).To(MatchJSON(`{"generation":1,"token":"synthetic-2"}`))
	})

	It("ignores foreign pods and avoids repeated probes for genuine permission denials", func() {
		name, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		pod := run(first, "one", name)
		foreign := pod.DeepCopy()
		foreign.UID = "foreign"
		_, err = manager.Ensure(ctx, first, firstDisk, foreign, 1)
		Expect(err).To(HaveOccurred())
		probes := 0
		manager.Transport = transport(func(req *http.Request) (*http.Response, error) {
			Expect(req.URL.Path).To(Equal("/rest/v1/lssystem"))
			probes++
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		})
		for range 3 {
			Expect(manager.Ensure(ctx, first, firstDisk, pod, 1)).To(Equal(name))
		}
		Expect(probes).To(Equal(1))
	})

	It("keeps a second disk reservation on cancellation and reclaims only after the last worker stops", func() {
		name, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(manager.Ensure(ctx, second, secondDisk, nil, 0)).To(Equal(name))
		secrets := kube.CoreV1().Secrets(protected)
		Expect(secrets.Delete(ctx, firstDisk.Name, meta.DeleteOptions{})).To(Succeed())
		Expect(manager.Sweep(ctx)).To(Succeed())
		_, err = secrets.Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		pod := run(second, "two", name)
		Expect(secrets.Delete(ctx, secondDisk.Name, meta.DeleteOptions{})).To(Succeed())
		Expect(manager.Sweep(ctx)).To(Succeed())
		_, err = secrets.Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(kube.CoreV1().Pods(protected).Delete(ctx, pod.Name, meta.DeleteOptions{})).To(Succeed())
		Expect(manager.Sweep(ctx)).To(Succeed())
		_, err = secrets.Get(ctx, name, meta.GetOptions{})
		Expect(err).To(HaveOccurred())
	})

	DescribeTable("stops the old worker without changing its mounted session on identity change", func(action string) {
		name, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		pod := run(first, "one", name)
		secrets := kube.CoreV1().Secrets("admin")
		replacement := source.DeepCopy()
		replacement.ResourceVersion = "2"
		switch action {
		case "delete":
			Expect(secrets.Delete(ctx, source.Name, meta.DeleteOptions{})).To(Succeed())
		case "replace":
			Expect(secrets.Delete(ctx, source.Name, meta.DeleteOptions{})).To(Succeed())
			replacement.UID = "new-admin-credential"
			_, err = secrets.Create(ctx, replacement, meta.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		case "account", "endpoint", "ambiguous":
			switch action {
			case "account":
				replacement.Data["STORAGE_USERNAME"] = []byte("other")
			case "endpoint":
				replacement.Data["STORAGE_HOSTNAME"] = []byte("other.example")
			case "ambiguous":
				replacement.Data["username"] = []byte("other")
			}
			_, err = secrets.Update(ctx, replacement, meta.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		_, err = manager.Ensure(ctx, first, firstDisk, pod, 1)
		Expect(manager.IdentityChanged(err)).To(BeTrue())
		Expect(loginCount.Load()).To(Equal(int32(1)))
		if action == "replace" || action == "account" {
			next, err := manager.Ensure(ctx, second, secondDisk, nil, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(next).NotTo(Equal(name))
			Expect(loginCount.Load()).To(Equal(int32(2)))
		}
		old, err := kube.CoreV1().Secrets(protected).Get(ctx, name, meta.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(old.Data["session.json"]).To(MatchJSON(`{"generation":1,"token":"synthetic-1"}`))
	}, Entry("replacement", "replace"), Entry("deletion", "delete"), Entry("account", "account"), Entry("endpoint", "endpoint"), Entry("ambiguous aliases", "ambiguous"))

	It("suppresses denied logins until the administrator changes the credential", func() {
		manager.Transport = transport(func(req *http.Request) (*http.Response, error) {
			loginCount.Add(1)
			return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("synthetic-password"))}, nil
		})
		_, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("synthetic"))
		attempts, err := kube.CoreV1().Secrets(protected).List(ctx, meta.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		for _, s := range attempts.Items {
			if !strings.HasPrefix(s.Name, "offload-session-") {
				continue
			}
			Expect(s.Annotations).NotTo(HaveKey("forklift.konveyor.io/login-until"))
		}
		_, err = manager.Ensure(ctx, second, secondDisk, nil, 0)
		Expect(err).To(HaveOccurred())
		Expect(loginCount.Load()).To(Equal(int32(1)))
		source.Data["STORAGE_PASSWORD"] = []byte("rotated")
		source.ResourceVersion = "2"
		_, err = kube.CoreV1().Secrets("admin").Update(ctx, source, meta.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		manager.Transport = array
		name, err := manager.Ensure(ctx, second, secondDisk, nil, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(name).NotTo(BeEmpty())
		Expect(loginCount.Load()).To(Equal(int32(2)))
	})

	It("refuses to launch a managed worker with a raw array credential", func() {
		firstDisk.Data["STORAGE_PASSWORD"] = []byte("synthetic-password")
		_, err := manager.Ensure(ctx, first, firstDisk, nil, 0)
		Expect(err).To(HaveOccurred())
		Expect(loginCount.Load()).To(BeZero())
	})

})
